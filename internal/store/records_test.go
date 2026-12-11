package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"shokai/internal/model"
)

// 0022: form versions, honest legacy baseline, final submission,
// audit filtering/IP, deadline times and exception deadlines.

func TestRecordsMigration0022(t *testing.T) {
	for _, through := range []string{"0011_question_types.sql", "0021_search_and_lists.sql"} {
		path := legacyDB(t, through)
		db, err := sql.Open("sqlite", "file:"+path)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{
			`INSERT INTO questions(id,case_id,position,label,type) VALUES(1,1,1,'件数','number'),(2,2,1,'件数','number')`,
			// Submitted value with a private draft beside it, and a
			// draft-only row that must get no baseline.
			`INSERT INTO answers(case_recipient_id,question_id,value,draft_value) VALUES(1,1,'42','43'),(2,2,'','9')`,
			`INSERT INTO audit_log(actor_user_id,action,entity_type,entity_id,detail) VALUES(1,'case.create','case',1,'旧記録')`,
		} {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("%s %s: %v", through, q, err)
			}
		}
		db.Close()
		st, err := Open(path)
		if err != nil {
			t.Fatalf("%s: %v", through, err)
		}
		vs, _ := st.ListFormSubmissionsForRecipient(1)
		if len(vs) != 1 || !vs[0].Legacy || vs[0].SubmittedBy != 0 || !vs[0].CreatedAt.IsZero() ||
			vs[0].CorrectionReason != "" || vs[0].Values[1] != "42" {
			t.Fatalf("%s baseline invented history: %+v", through, vs)
		}
		if vs, _ := st.ListFormSubmissionsForRecipient(2); len(vs) != 0 {
			t.Fatalf("%s draft-only baseline %+v", through, vs)
		}
		rows, _ := st.AnswerRowsByRecipient(1)
		if len(rows) != 1 || !rows[0].HasDraft || rows[0].DraftValue != "43" {
			t.Fatalf("%s draft lost %+v", through, rows)
		}
		c, _ := st.GetCase(1)
		if !c.LinksAllowed || c.DeadlineTime != "" {
			t.Fatalf("%s existing case changed %+v", through, c)
		}
		logs, _ := st.ListAuditForCase(1)
		if len(logs) != 1 || logs[0].SourceIP != "" {
			t.Fatalf("%s old audit IP %+v", through, logs)
		}
		// The next submission is a correction and needs a reason.
		if _, err := st.SubmitFormAnswers(1, map[int64]string{1: "44"}, FormSubmissionMeta{ActorID: 2}); !errors.Is(err, ErrCorrectionReasonRequired) {
			t.Fatalf("%s reasonless correction %v", through, err)
		}
		v, err := st.SubmitFormAnswers(1, map[int64]string{1: "44"},
			FormSubmissionMeta{ActorID: 2, CorrectionReason: "集計誤り"})
		if err != nil || v.Version != 2 {
			t.Fatalf("%s v2 %+v %v", through, v, err)
		}
		st.Close()
		st2, err := Open(path) // idempotent
		if err != nil {
			t.Fatal(err)
		}
		if vs, _ := st2.ListFormSubmissionsForRecipient(1); len(vs) != 2 {
			t.Fatalf("%s reopen %+v", through, vs)
		}
		st2.Close()
	}
}

func TestFormVersionsDraftsProxyAndPrevious(t *testing.T) {
	st := newTestStore(t)
	a := mkOrg(t, st, "取りまとめ", "a", "internal", 0)
	b := mkOrg(t, st, "担当課", "b", "internal", 0)
	ua := mkUser(t, st, a, "A", "a@x", "staff")
	ub := mkUser(t, st, b, "B", "b@x", "staff")
	mk := func(title string, prev int64) int64 {
		id, err := st.CreateCase(NewCase{Kind: "internal", Title: title, SenderOrgID: a, OwnerOrgID: a,
			OwnerUserID: ua, Status: "sent", ResponseMethod: "form", RecipientOrg: []int64{b},
			PreviousCaseID: prev, Questions: []model.Question{{Label: "件数", Type: "number", Required: true}}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	prev := mk("前回", 0)
	recs, _ := st.ListRecipients(prev)
	qs, _ := st.ListQuestions(prev)
	rid, qid := recs[0].ID, qs[0].ID
	if err := st.SaveDraftAnswers(rid, map[int64]string{qid: "999"}); err != nil {
		t.Fatal(err)
	}
	if vs, _ := st.ListFormSubmissionsForRecipient(rid); len(vs) != 0 {
		t.Fatal("draft became a version")
	}
	received := time.Date(2026, 12, 10, 0, 30, 0, 0, time.UTC)
	v1, err := st.SubmitFormAnswers(rid, map[int64]string{qid: "10"}, FormSubmissionMeta{ActorID: ub})
	if err != nil || v1.Version != 1 || v1.CorrectionReason != "" {
		t.Fatalf("v1 %+v %v", v1, err)
	}
	_ = st.SaveDraftAnswers(rid, map[int64]string{qid: "888"})
	if _, err := st.SubmitFormAnswers(rid, map[int64]string{qid: "11"}, FormSubmissionMeta{ActorID: ua, Proxy: true,
		ReceivedAt: received, ReceivedMethod: "mail"}); !errors.Is(err, ErrCorrectionReasonRequired) {
		t.Fatalf("proxy correction without reason %v", err)
	}
	v2, err := st.SubmitFormAnswers(rid, map[int64]string{qid: "11"}, FormSubmissionMeta{ActorID: ua, Proxy: true,
		ReceivedAt: received, ReceivedMethod: "mail", CorrectionReason: "メールで訂正"})
	if err != nil || !v2.Proxy || !v2.ReceivedAt.Equal(received) || v2.ReceivedMethod != "mail" {
		t.Fatalf("v2 %+v %v", v2, err)
	}
	vs, _ := st.ListFormSubmissionsForRecipient(rid)
	if len(vs) != 2 || vs[0].Values[qid] != "10" || vs[1].Values[qid] != "11" || vs[1].SubmittedByName != "A" {
		t.Fatalf("versions %+v", vs)
	}
	_ = st.SaveDraftAnswers(rid, map[int64]string{qid: "777"})
	cur := mk("今回", prev)
	c, _ := st.GetCase(cur)
	_, vals, err := st.PreviousSubmittedAnswers(c, b, ub)
	if err != nil || len(vals) != 1 {
		t.Fatalf("previous %v %v", vals, err)
	}
	for _, v := range vals {
		if v != "11" {
			t.Fatalf("previous reference = %q, want latest version 11 (not draft 777)", v)
		}
	}
}

func TestAuditFilterIPAndDeadlines(t *testing.T) {
	st := newTestStore(t)
	a := mkOrg(t, st, "取りまとめ", "a", "internal", 0)
	b := mkOrg(t, st, "担当課", "b", "internal", 0)
	ua := mkUser(t, st, a, "A", "a@x", "staff")
	ub := mkUser(t, st, b, "B", "b@x", "staff")
	noLinks := false
	id, err := st.CreateCase(NewCase{Kind: "internal", Title: "期限", SenderOrgID: a, OwnerOrgID: a,
		OwnerUserID: ua, Status: "sent", ResponseMethod: "file", RecipientOrg: []int64{b},
		Deadline: "2027-01-31", DeadlineTime: "17:00", LinksAllowed: &noLinks,
		Cadence: "monthly"})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := st.GetCase(id)
	if c.DeadlineText() != "2027-01-31 17:00" || c.LinksAllowed || c.DeadlineAnchorDay != 31 {
		t.Fatalf("case %+v", c)
	}
	// Time-only change is recorded; unchanged is not.
	if _, err := st.ChangeDeadlineWithTime(id, "2027-01-31", "17:00", ua, "x"); !errors.Is(err, ErrDeadlineUnchanged) {
		t.Fatalf("unchanged %v", err)
	}
	if _, err := st.ChangeDeadlineWithTime(id, "2027-01-31", "12:00", ua, "正午締切に"); err != nil {
		t.Fatal(err)
	}
	changes, _ := st.ListDeadlineChanges(id)
	if len(changes) != 1 || changes[0].OldDeadlineTime != "17:00" || changes[0].NewDeadlineTime != "12:00" {
		t.Fatalf("changes %+v", changes)
	}
	recs, _ := st.ListRecipients(id)
	if err := st.SetRecipientDeadlineOverride(recs[0].ID, ua, "2027-02-05", "09:00", ""); err == nil {
		t.Fatal("override without reason")
	}
	if err := st.SetRecipientDeadlineOverride(recs[0].ID, ua, "2027-02-05", "09:00", "システム移行"); err != nil {
		t.Fatal(err)
	}
	c, _ = st.GetCase(id)
	recs, _ = st.ListRecipients(id)
	if c.Deadline != "2027-01-31" || c.RecipientDeadline(recs[0]) != "2027-02-05 09:00" {
		t.Fatalf("override moved case or lost: %+v %+v", c, recs[0])
	}
	// Reminder worklist chases the exception date, not the case date.
	if targets, _ := st.ListReminderTargets(a, "2027-02-01"); len(targets) != 0 {
		t.Fatalf("reminded before exception deadline %+v", targets)
	}
	if targets, _ := st.ListReminderTargets(a, "2027-02-05"); len(targets) != 1 || targets[0].Deadline != "2027-02-05" {
		t.Fatalf("targets %+v", targets)
	}
	// Next edition: date advances by anchor, time and link choice
	// carry, the exception does not.
	next, err := st.CreateNextEdition(id, ua)
	if err != nil {
		t.Fatal(err)
	}
	nc, _ := st.GetCase(next)
	nrecs, _ := st.ListRecipients(next)
	if nc.Deadline != "2027-02-28" || nc.DeadlineTime != "12:00" || nc.LinksAllowed ||
		len(nrecs) != 1 || nrecs[0].DeadlineOverride != "" {
		t.Fatalf("next %+v %+v", nc, nrecs)
	}

	// Audit IP: request clone only; filters and pagination.
	_ = st.WithSourceIP("192.0.2.10").Audit(ua, "case.status", "case", id, "一つ目")
	_ = st.Audit(ub, "case.status", "case", id, "CLI")
	_ = st.WithSourceIP("192.0.2.11").Audit(ua, "export.case_zip", "case", next, "別案件")
	for i := 0; i < 5; i++ {
		_ = st.Audit(ua, "case.update", "case", id, "頁")
	}
	entries, total, _ := st.ListAuditFiltered(AuditFilter{CaseID: id, ActorID: ua, Action: "case.status"}, 100, 0)
	if total != 1 || entries[0].SourceIP != "192.0.2.10" {
		t.Fatalf("filtered %+v %d", entries, total)
	}
	entries, total, _ = st.ListAuditFiltered(AuditFilter{CaseID: id}, 3, 3)
	if total != 7 || len(entries) != 3 {
		t.Fatalf("page %d %d", total, len(entries))
	}
	if entries, total, _ = st.ListAuditFiltered(AuditFilter{From: "2999-01-01T00:00:00Z"}, 0, 0); total != 0 || len(entries) != 0 {
		t.Fatal("period filter")
	}
	uid := c.UID()
	if got, _ := st.CaseIDByUID(uid); got != id {
		t.Fatalf("UID %s -> %d", uid, got)
	}
	if got, _ := st.CaseIDByUID("SHK-999999"); got != 0 {
		t.Fatal("missing UID resolved")
	}
}

func TestFinalSubmissionAccidentAndPurge(t *testing.T) {
	st := newTestStore(t)
	a := mkOrg(t, st, "取りまとめ", "a", "internal", 0)
	b := mkOrg(t, st, "担当課", "b", "internal", 0)
	x := mkOrg(t, st, "外部省", "x", "external", 0)
	ua := mkUser(t, st, a, "A", "a@x", "staff")
	admin := mkUser(t, st, a, "管理者", "admin@x", "admin")
	id, _ := st.CreateCase(NewCase{Kind: "external_incoming", Title: "受照会", SenderOrgID: x, OwnerOrgID: a,
		OwnerUserID: ua, Status: "in_progress", ResponseMethod: "file", FileHandoff: model.FileHandoffUpload, RecipientOrg: []int64{b}})
	recs, _ := st.ListRecipients(id)
	// Same bytes as a recipient submission and as the final file.
	storage := "same-bytes"
	path := st.AttachmentFilePath(id, storage)
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	_ = os.WriteFile(path, []byte("sensitive"), 0o644)
	if _, err := st.CreateSubmission(recs[0].ID, ua, "", false,
		[]model.SubmissionFile{{FileName: "b.csv", Size: 9, StorageName: storage, SHA256: "abc"}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateFinalSubmission(id, ua, time.Now(), "mail", "", "", nil, nil); err == nil {
		t.Fatal("empty final")
	}
	v, err := st.CreateFinalSubmission(id, ua, time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC),
		"external_system", "環第123号", "登録済み",
		[]model.FinalSubmissionFile{{FileName: "final.csv", Size: 9, StorageName: storage, SHA256: "abc"}}, nil)
	if err != nil || v.Version != 1 {
		t.Fatalf("final %+v %v", v, err)
	}
	if _, err := st.CreateFinalSubmission(id, ua, time.Now(), "mail", "", "", nil,
		[]model.FinalSubmissionLink{{ExternalFileReference: model.ExternalFileReference{Location: "https://example.jp/final"}}}); err != nil {
		t.Fatal(err)
	}
	// Backup/check inventory sees the final file (one path, two rows).
	inv, err := collectFileRefs(st.db)
	if err != nil || len(inv.Refs) != 1 {
		t.Fatalf("inventory %+v %v", inv, err)
	}
	for _, ref := range inv.Refs {
		if len(ref.Rows) != 2 {
			t.Fatalf("rows %v", ref.Rows)
		}
	}
	n, err := st.HideAccidentItem(admin, AccidentFinalFile, v.Files[0].ID, id, model.HidePersonalData)
	if err != nil || n != 2 {
		t.Fatalf("cross-table hide n=%d %v", n, err)
	}
	finals, _ := st.ListFinalSubmissions(id)
	if finals[0].Files[0].FileName != "" || finals[0].Files[0].SHA256 != "" || !finals[0].Files[0].IsHidden() {
		t.Fatalf("masked %+v", finals[0].Files[0])
	}
	subs, _ := st.ListSubmissionsForCase(id)
	if !subs[0].Files[0].IsHidden() {
		t.Fatal("recipient copy stayed downloadable")
	}
	rep, err := st.PurgeHiddenItems()
	if err != nil || rep.FileRowsPurged != 2 || rep.PhysicalFilesRemoved != 1 {
		t.Fatalf("purge %+v %v", rep, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("bytes remain")
	}
	// Final records are external-incoming only.
	internal, _ := st.CreateCase(NewCase{Kind: "internal", Title: "内", SenderOrgID: a, OwnerOrgID: a,
		Status: "sent", ResponseMethod: "file", RecipientOrg: []int64{b}})
	if _, err := st.CreateFinalSubmission(internal, ua, time.Now(), "mail", "", "", nil,
		[]model.FinalSubmissionLink{{ExternalFileReference: model.ExternalFileReference{Location: "https://example.jp/x"}}}); err == nil {
		t.Fatal("final on internal case")
	}
}
