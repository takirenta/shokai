package store

import (
	"database/sql"
	"testing"
	"time"

	"shokai/internal/model"
)

// Migration 0016 rebuilds case_recipients to widen its status
// CHECK, with five tables referencing it. Both starting points that
// matter — a v0.1.1-era database (through 0011) and current master
// before this round (through 0015, submissions included) — must
// come through with every referencing row intact and foreign keys
// back on.
func TestExceptionsMigrationFromV011AndCurrent(t *testing.T) {
	for _, through := range []string{"0011_question_types.sql", "0015_periodic_cadences.sql"} {
		path := legacyDB(t, through)
		db, _ := sql.Open("sqlite", "file:"+path)
		stmts := []string{
			`INSERT INTO questions(id,case_id,position,label,type) VALUES(1,1,1,'q','text')`,
			`INSERT INTO answers(case_recipient_id,question_id,value) VALUES(1,1,'答え')`,
			`INSERT INTO comments(case_id,author_user_id,body,case_recipient_id) VALUES(1,1,'質疑',1)`,
			`INSERT INTO reminders(assignment_id,reminded_by,method) VALUES(1,1,'phone')`,
			`INSERT INTO extension_requests(case_id,case_recipient_id,requested_by,requested_deadline,reason) VALUES(1,1,2,'2027-01-01','繁忙')`,
		}
		if through > "0011_question_types.sql" {
			stmts = append(stmts,
				`INSERT INTO submissions(id,case_recipient_id,version,submitted_by,note,proxy) VALUES(1,1,1,1,'旧代理',1)`,
				`INSERT INTO submission_files(submission_id,file_name,storage_name,sha256) VALUES(1,'old.csv','abc','hash')`,
				`INSERT INTO submission_links(submission_id,location) VALUES(1,'https://example.jp/a.xlsx')`)
		}
		for _, q := range stmts {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("%s %s: %v", through, q, err)
			}
		}
		db.Close()

		st, err := Open(path)
		if err != nil {
			t.Fatalf("%s: %v", through, err)
		}
		for table, want := range map[string]int{
			"case_recipients": 3, "answers": 1, "comments": 1,
			"reminders": 1, "extension_requests": 1,
		} {
			var n int
			if err := st.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil || n != want {
				t.Errorf("%s %s = %d (%v), want %d", through, table, n, err, want)
			}
		}
		// Foreign keys are enforced again after the migration.
		if _, err := st.db.Exec(`INSERT INTO answers(case_recipient_id,question_id,value) VALUES(999,1,'x')`); err == nil {
			t.Errorf("%s: foreign keys left off", through)
		}
		// The new statuses and reason record work on old rows.
		if err := st.SetRecipientStatusWithReason(1, model.RecipientNotApplicable, "対象なし", 2); err != nil {
			t.Fatal(err)
		}
		rec, _ := st.GetRecipient(1)
		if rec.Status != model.RecipientNotApplicable || rec.StatusReason != "対象なし" || rec.StatusSetBy != 2 {
			t.Fatalf("%s recipient %+v", through, rec)
		}
		if err := st.SetCaseStatusWithReason(2, model.CaseCancelled, "取り下げ", 1); err != nil {
			t.Fatal(err)
		}
		if c, _ := st.GetCase(2); c.Status != model.CaseCancelled || c.StatusReason != "取り下げ" {
			t.Fatalf("%s case %+v", through, c)
		}
		if through > "0011_question_types.sql" {
			subs, _ := st.ListSubmissionsForRecipient(1)
			if len(subs) != 1 || len(subs[0].Files) != 1 || len(subs[0].Links) != 1 {
				t.Fatalf("old submission lost: %+v", subs)
			}
			// A pre-0016 proxy row honestly does not know when the
			// material arrived; nothing invents a date for it.
			if !subs[0].Proxy || !subs[0].ReceivedAt.IsZero() || subs[0].ReceivedMethod != "" || subs[0].Files[0].Carried {
				t.Fatalf("old proxy facts invented: %+v", subs[0])
			}
		}
		st.Close()
	}
}

func TestExceptionStoreRecords(t *testing.T) {
	st, _ := Open(t.TempDir() + "/x.db")
	defer st.Close()
	a, _ := st.CreateOrganization("A", "a")
	b, _ := st.CreateOrganization("B", "b")
	c, _ := st.CreateOrganization("C", "c")
	u, _ := st.CreateUser(a, "u", "u@x", "staff", "x", false)
	id, _ := st.CreateCase(NewCase{Kind: "internal", Title: "照会", SenderOrgID: a, OwnerOrgID: a,
		OwnerUserID: u, Status: "sent", FileHandoff: model.FileHandoffUpload, RecipientOrg: []int64{b}})
	recs, _ := st.ListRecipients(id)

	// Added after issuance, once only, in one transaction.
	added, err := st.AddRecipients(id, []int64{c})
	if err != nil || added[0].Status != model.RecipientSent {
		t.Fatalf("add %+v %v", added, err)
	}
	if _, err := st.AddRecipients(id, []int64{c}); err != ErrRecipientExists {
		t.Fatalf("add again %v", err)
	}
	if has, _ := st.RecipientHasResponse(recs[0].ID); has {
		t.Fatal("empty row has a response")
	}

	// A direct submission never keeps proxy facts, even if handed
	// them; a proxy one keeps exactly what it was given.
	received := time.Date(2026, 12, 10, 0, 30, 0, 0, time.UTC)
	v, err := st.CreateSubmissionRecord(recs[0].ID, u, "", false, received, model.ReceivedByMail,
		nil, []model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{Location: "https://example.jp/a.xlsx"}}})
	if err != nil || !v.ReceivedAt.IsZero() || v.ReceivedMethod != "" {
		t.Fatalf("direct facts %+v %v", v, err)
	}
	v, err = st.CreateSubmissionRecord(added[0].ID, u, "", true, received, model.ReceivedByMail,
		[]model.SubmissionFile{{FileName: "m.csv", StorageName: "s", SHA256: "h", Carried: true}}, nil)
	if err != nil || !v.ReceivedAt.Equal(received) || v.ReceivedMethod != "mail" {
		t.Fatalf("proxy facts %+v %v", v, err)
	}
	subs, _ := st.ListSubmissionsForRecipient(added[0].ID)
	if !subs[0].Files[0].Carried || subs[0].SubmittedBy != u {
		t.Fatalf("carried/registrar %+v", subs[0])
	}
	// A reason-less move clears the previous status's reason.
	_ = st.SetRecipientStatusWithReason(recs[0].ID, model.RecipientReturned, "直して", u)
	_ = st.UpdateRecipientStatus(recs[0].ID, model.RecipientDrafting)
	if rec, _ := st.GetRecipient(recs[0].ID); rec.StatusReason != "" || rec.StatusSetBy != 0 {
		t.Fatalf("stale reason %+v", rec)
	}
}
