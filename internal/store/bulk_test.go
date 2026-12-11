package store

import (
	"database/sql"
	"errors"
	"testing"

	"shokai/internal/model"
)

// The transaction guarantee behind bulk work: a row that moved
// since the caller checked refuses the whole action, audit rows
// included.
func TestBulkTransactionRollback(t *testing.T) {
	st := newTestStore(t)
	a, _ := st.CreateOrganization("A", "a")
	b, _ := st.CreateOrganization("B", "b")
	c, _ := st.CreateOrganization("C", "c")
	u, _ := st.CreateUser(a, "u", "u@x", "staff", "x", false)
	id, _ := st.CreateCase(NewCase{Kind: "internal", Title: "照会", SenderOrgID: a, OwnerOrgID: a,
		OwnerUserID: u, Status: "sent", RecipientOrg: []int64{b, c}})
	recs, _ := st.ListRecipients(id)
	states, _ := st.CaseRecipientStates(id)
	rows := []BulkTransition{
		{Recipient: recs[0], State: states[recs[0].ID], AuditDetail: "B 一括"},
		{Recipient: recs[1], State: states[recs[1].ID], AuditDetail: "C 一括"},
	}
	// C submits between the check and the write: its status in the
	// transaction is no longer the checked one.
	_ = st.UpdateRecipientStatus(recs[1].ID, model.RecipientAnswered)
	if err := st.ApplyBulkRecipientStatus(id, model.RecipientDone, u, rows); !errors.Is(err, ErrBulkConflict) {
		t.Fatalf("stale bulk %v", err)
	}
	if r, _ := st.GetRecipient(recs[0].ID); r.Status != model.RecipientSent {
		t.Fatalf("partial write %+v", r)
	}
	if logs, _ := st.ListAuditForCase(id); len(logs) != 0 {
		t.Fatalf("audit rows from a refused bulk %+v", logs)
	}
	// A submission arriving without a status move (a link recorded
	// on a sent row) also refuses: the no-submission reason the
	// caller prepared is no longer the fact.
	recs, _ = st.ListRecipients(id)
	states, _ = st.CaseRecipientStates(id)
	rows = []BulkTransition{{Recipient: recs[0], State: states[recs[0].ID], Reason: "提出なし", AuditDetail: "B"}}
	_, _ = st.CreateSubmission(recs[0].ID, u, "", false, nil, []model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{Location: "https://example.jp/x"}}})
	_ = st.UpdateRecipientStatus(recs[0].ID, model.RecipientSent) // same status, different fact
	if err := st.ApplyBulkRecipientStatus(id, model.RecipientDone, u, rows); !errors.Is(err, ErrBulkConflict) {
		t.Fatalf("response changed %v", err)
	}
	// Reminders: all-missing recomputes (B is still sent, C answered).
	got, err := st.RecordReminders(id, nil, u, model.ReminderMail, "")
	if err != nil || len(got) != 1 || got[0].ID != recs[0].ID {
		t.Fatalf("all missing %+v %v", got, err)
	}
	if _, err := st.RecordReminders(id, []int64{recs[0].ID, recs[1].ID}, u, model.ReminderMail, ""); !errors.Is(err, ErrBulkConflict) {
		t.Fatalf("selected ineligible %v", err)
	}
	if st2, _ := st.RecipientReminderStats(id); st2[recs[0].ID].Count != 1 {
		t.Fatalf("reminder written by refused action %+v", st2)
	}
	// Template replacement is one transaction and refuses a row
	// that is not a live current template.
	v1, _ := st.CreateAttachment(model.Attachment{CaseID: id, FileName: "v1.csv", StorageName: "s1", Kind: model.AttachmentTemplate})
	if _, _, err := st.CreateTemplateReplacement(model.Attachment{CaseID: id, FileName: "v2.csv", StorageName: "s2"}, v1+999, "x"); !errors.Is(err, ErrTemplateNotCurrent) {
		t.Fatalf("replace missing %v", err)
	}
	if atts, _ := st.ListAttachments(id); len(atts) != 1 {
		t.Fatalf("refused replacement registered %+v", atts)
	}
}

// Migration 0019 from a v0.1.1-era database (0011) and from current
// master before this round (0018): old attachments become
// references (never guessed templates), old comments plain, and the
// new marking works on the old rows.
func TestBulkNoticesTemplatesMigration(t *testing.T) {
	for _, through := range []string{"0011_question_types.sql", "0018_accident_hiding.sql"} {
		path := legacyDB(t, through)
		db, _ := sql.Open("sqlite", "file:"+path)
		for _, q := range []string{
			`INSERT INTO attachments(id,case_id,file_name,storage_name,uploaded_by) VALUES(1,1,'旧様式らしきもの.csv','abc',1)`,
			`INSERT INTO comments(case_id,author_user_id,body) VALUES(1,1,'旧コメント')`,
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
		att, _ := st.GetAttachment(1)
		if att.Kind != model.AttachmentReference || att.TemplateState != "" || att.ReplacesAttachmentID != 0 {
			t.Fatalf("%s old attachment guessed: %+v", through, att)
		}
		comments, _ := st.ListComments(1)
		if len(comments) != 1 || comments[0].Kind != model.CommentPlain {
			t.Fatalf("%s old comments %+v", through, comments)
		}
		if _, err := st.AddNotice(1, 1, "共通連絡"); err != nil {
			t.Fatal(err)
		}
		comments, _ = st.ListComments(1)
		if len(comments) != 2 || comments[1].Kind != model.CommentNotice || comments[1].RecipientID != 0 {
			t.Fatalf("%s notice %+v", through, comments)
		}
		if ok, err := st.ClassifyAttachment(1, model.AttachmentTemplate, model.TemplateCurrent, ""); !ok || err != nil {
			t.Fatalf("%s classify %v %v", through, ok, err)
		}
		if cur, _ := st.ListCurrentTemplates(1); len(cur) != 1 {
			t.Fatalf("%s current %+v", through, cur)
		}
		// The CHECKs hold at the database, not only in the model.
		if _, err := st.db.Exec(`UPDATE attachments SET kind='form' WHERE id=1`); err == nil {
			t.Fatalf("%s attachment kind CHECK", through)
		}
		if _, err := st.db.Exec(`UPDATE comments SET kind='announcement' WHERE case_id=1`); err == nil {
			t.Fatalf("%s comment kind CHECK", through)
		}
		st.Close()
	}
}
