package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"shokai/internal/model"
)

// Stale screens, double clicks and state that moved after the web
// check: every guard here re-reads inside the write transaction.

type guardFixture struct {
	st      *Store
	a, b, c int64
	u       int64
}

func newGuardFixture(t *testing.T) guardFixture {
	t.Helper()
	st := newTestStore(t)
	a, _ := st.CreateOrganization("A", "a")
	b, _ := st.CreateOrganization("B", "b")
	c, _ := st.CreateOrganization("C", "c")
	u, _ := st.CreateUser(a, "u", "u@x", "staff", "x", false)
	return guardFixture{st, a, b, c, u}
}

func (f guardFixture) caseWith(t *testing.T, status, method string, questions []model.Question, orgs ...int64) (int64, []model.Recipient) {
	t.Helper()
	id, err := f.st.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: "照会", SenderOrgID: f.a,
		OwnerOrgID: f.a, OwnerUserID: f.u, Status: status, ResponseMethod: method,
		Deadline: "2027-01-31", Questions: questions, RecipientOrg: orgs})
	if err != nil {
		t.Fatal(err)
	}
	recs, _ := f.st.ListRecipients(id)
	return id, recs
}

func link() []model.SubmissionLink {
	return []model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{Location: "https://example.jp/x.xlsx"}}}
}

func TestStaleCaseEditAndAtomicRollback(t *testing.T) {
	f := newGuardFixture(t)
	id, _ := f.caseWith(t, model.CaseDraft, model.ResponseForm,
		[]model.Question{{Label: "件数", Type: model.QuestionText}}, f.b)
	qs, _ := f.st.ListQuestions(id)
	token, _ := f.st.CaseEditToken(id)
	edit := CaseEdit{ExpectedToken: token, ActorID: f.u, Deadline: "2027-01-31",
		Basics:          CaseBasics{Title: "自分の題", OwnerUserID: f.u, ResponseMethod: model.ResponseForm},
		Questions:       []QuestionEdit{{ID: qs[0].ID, Question: model.Question{Label: "自分の項目", Type: model.QuestionText}}},
		RecipientOrgIDs: []int64{f.b, f.c},
		Audits:          []AuditRecord{{ActorID: f.u, Action: "case.update", EntityType: "case", EntityID: id, Detail: "x"}}}
	// Another editor saves first, through a different path.
	c, _ := f.st.GetCase(id)
	if err := f.st.UpdateCaseBasics(id, CaseBasics{Title: "相手の題", OwnerUserID: f.u,
		ResponseMethod: c.ResponseMethod, Cadence: c.EffectiveCadence()}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ApplyCaseEdit(id, edit); !errors.Is(err, ErrStaleState) {
		t.Fatalf("stale edit %v", err)
	}
	if c, _ := f.st.GetCase(id); c.Title != "相手の題" {
		t.Fatalf("stale edit overwrote title %q", c.Title)
	}
	if qs, _ := f.st.ListQuestions(id); qs[0].Label != "件数" {
		t.Fatalf("stale edit overwrote question %q", qs[0].Label)
	}
	if recs, _ := f.st.ListRecipients(id); len(recs) != 1 {
		t.Fatalf("stale edit changed recipients %+v", recs)
	}
	// A late failure (deadline moved with no reason, checked after
	// questions/recipients/basics/audit) rolls the whole edit back.
	edit.ExpectedToken, _ = f.st.CaseEditToken(id)
	edit.Deadline = "2027-02-15"
	if _, err := f.st.ApplyCaseEdit(id, edit); err == nil {
		t.Fatal("reasonless deadline move accepted")
	}
	if c, _ := f.st.GetCase(id); c.Title != "相手の題" || c.Deadline != "2027-01-31" {
		t.Fatalf("partial edit applied %+v", c)
	}
	if qs, _ := f.st.ListQuestions(id); qs[0].Label != "件数" {
		t.Fatalf("partial question edit %q", qs[0].Label)
	}
	if recs, _ := f.st.ListRecipients(id); len(recs) != 1 {
		t.Fatalf("partial recipient edit %+v", recs)
	}
	if logs, _ := f.st.ListAuditForCase(id); len(logs) != 0 {
		t.Fatalf("audit from a rolled-back edit %+v", logs)
	}
	// The same edit with a reason commits as one.
	edit.DeadlineReason = "提出先の都合"
	moved, err := f.st.ApplyCaseEdit(id, edit)
	if err != nil || !moved {
		t.Fatalf("fresh edit moved=%v err=%v", moved, err)
	}
	if c, _ := f.st.GetCase(id); c.Title != "自分の題" || c.Deadline != "2027-02-15" {
		t.Fatalf("fresh edit %+v", c)
	}
}

func TestAnswerDraftAndFormGuards(t *testing.T) {
	f := newGuardFixture(t)
	id, recs := f.caseWith(t, model.CaseSent, model.ResponseForm,
		[]model.Question{{Label: "件数", Type: model.QuestionText}}, f.b)
	qs, _ := f.st.ListQuestions(id)
	rid := recs[0].ID
	shown, _ := f.st.AnswerToken(rid)
	// A colleague's draft lands first.
	if err := f.st.SaveDraftAnswersGuarded(rid, map[int64]string{qs[0].ID: "相手"}, shown, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.st.SaveDraftAnswersGuarded(rid, map[int64]string{qs[0].ID: "自分"}, shown, false, nil); !errors.Is(err, ErrStaleState) {
		t.Fatalf("lost draft update %v", err)
	}
	if _, err := f.st.SubmitFormAnswers(rid, map[int64]string{qs[0].ID: "自分"},
		FormSubmissionMeta{ActorID: f.u, ExpectedToken: shown}); !errors.Is(err, ErrStaleState) {
		t.Fatalf("stale form submit %v", err)
	}
	// Fresh token submits; a draft beside the submitted row does
	// not un-submit it.
	fresh, _ := f.st.AnswerToken(rid)
	if _, err := f.st.SubmitFormAnswersAudited(rid, map[int64]string{qs[0].ID: "10"},
		FormSubmissionMeta{ActorID: f.u, ExpectedToken: fresh},
		func(model.FormSubmission) AuditRecord {
			return AuditRecord{ActorID: f.u, Action: "recipient.answer", EntityType: "case", EntityID: id, Detail: "x"}
		}); err != nil {
		t.Fatal(err)
	}
	fresh, _ = f.st.AnswerToken(rid)
	if err := f.st.SaveDraftAnswersGuarded(rid, map[int64]string{qs[0].ID: "11"}, fresh, false, nil); err != nil {
		t.Fatal(err)
	}
	if r, _ := f.st.GetRecipient(rid); r.Status != model.RecipientAnswered {
		t.Fatalf("draft un-submitted the row %s", r.Status)
	}
	// Done and closed refuse in the store, whatever the web saw.
	_ = f.st.UpdateRecipientStatus(rid, model.RecipientDone)
	fresh, _ = f.st.AnswerToken(rid)
	if err := f.st.SaveDraftAnswersGuarded(rid, map[int64]string{qs[0].ID: "12"}, fresh, false, nil); !errors.Is(err, ErrRecipientNotEditable) {
		t.Fatalf("draft on done row %v", err)
	}
	if _, err := f.st.SubmitFormAnswers(rid, map[int64]string{qs[0].ID: "12"},
		FormSubmissionMeta{ActorID: f.u, ExpectedToken: fresh, CorrectionReason: "x"}); !errors.Is(err, ErrRecipientNotEditable) {
		t.Fatalf("form submit on done row %v", err)
	}
}

func TestSubmissionAndReviewVersionGuards(t *testing.T) {
	f := newGuardFixture(t)
	id, recs := f.caseWith(t, model.CaseSent, model.ResponseFile, nil, f.b, f.c)
	for _, r := range recs {
		if _, err := f.st.CreateSubmission(r.ID, f.u, "", false, nil, link()); err != nil {
			t.Fatal(err)
		}
	}
	states, _ := f.st.CaseRecipientStates(id)
	// Version 2 lands on the first row, status unchanged.
	if _, err := f.st.CreateSubmission(recs[0].ID, f.u, "", false, nil, link()); err != nil {
		t.Fatal(err)
	}
	audit := AuditRecord{ActorID: f.u, Action: "recipient.status", EntityType: "case", EntityID: id, Detail: "x"}
	if err := f.st.SetRecipientStatusWithReasonAudited(recs[0].ID, states[recs[0].ID],
		model.RecipientDone, "", f.u, audit); !errors.Is(err, ErrStaleState) {
		t.Fatalf("unseen v2 completed individually %v", err)
	}
	rows := []BulkTransition{
		{Recipient: recs[0], State: states[recs[0].ID], AuditDetail: "B"},
		{Recipient: recs[1], State: states[recs[1].ID], AuditDetail: "C"},
	}
	if err := f.st.ApplyBulkRecipientStatus(id, model.RecipientDone, f.u, rows); !errors.Is(err, ErrBulkConflict) {
		t.Fatalf("unseen v2 completed in bulk %v", err)
	}
	if r, _ := f.st.GetRecipient(recs[1].ID); r.Status == model.RecipientDone {
		t.Fatal("bulk partially applied")
	}
	// Reviewing, done and a closed case refuse new submissions.
	_ = f.st.UpdateRecipientStatus(recs[0].ID, model.RecipientReviewing)
	if _, err := f.st.CreateSubmission(recs[0].ID, f.u, "", false, nil, link()); !errors.Is(err, ErrRecipientNotEditable) {
		t.Fatalf("submission while reviewing %v", err)
	}
	_ = f.st.UpdateRecipientStatus(recs[0].ID, model.RecipientDone)
	if _, err := f.st.CreateSubmission(recs[0].ID, f.u, "", false, nil, link()); !errors.Is(err, ErrRecipientNotEditable) {
		t.Fatalf("submission on done row %v", err)
	}
	if _, err := f.st.db.Exec(`UPDATE cases SET status=? WHERE id=?`, model.CaseClosed, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateSubmission(recs[1].ID, f.u, "", false, nil, link()); !errors.Is(err, ErrRecipientNotEditable) {
		t.Fatalf("submission on closed case %v", err)
	}
	states, _ = f.st.CaseRecipientStates(id)
	if err := f.st.SetRecipientStatusWithReasonAudited(recs[1].ID, states[recs[1].ID],
		model.RecipientDone, "", f.u, audit); !errors.Is(err, ErrRecipientNotEditable) {
		t.Fatalf("status change on closed case %v", err)
	}
}

func TestFinalExtensionAndCreationOnce(t *testing.T) {
	f := newGuardFixture(t)
	id, recs := f.caseWith(t, model.CaseSent, model.ResponseFile, nil, f.b)
	incoming, err := f.st.CreateCase(NewCase{Kind: model.CaseKindExternalIncoming, Title: "受照会",
		SenderOrgID: f.c, OwnerOrgID: f.a, OwnerUserID: f.u, Status: model.CaseInProgress,
		ResponseMethod: model.ResponseFile, RecipientOrg: []int64{f.b}})
	if err != nil {
		t.Fatal(err)
	}
	audit := func(v model.FinalSubmission) AuditRecord {
		return AuditRecord{ActorID: f.u, Action: "case.final", EntityType: "case", EntityID: incoming, Detail: "x"}
	}
	finalLink := []model.FinalSubmissionLink{{ExternalFileReference: model.ExternalFileReference{Location: "https://example.jp/final"}}}
	if _, err := f.st.CreateFinalSubmissionGuardedAudited(incoming, f.u, time.Now(), "mail", "", "", nil, finalLink, 0, audit); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateFinalSubmissionGuardedAudited(incoming, f.u, time.Now(), "mail", "", "", nil, finalLink, 0, audit); !errors.Is(err, ErrStaleState) {
		t.Fatalf("double-click final %v", err)
	}
	if vs, _ := f.st.ListFinalSubmissions(incoming); len(vs) != 1 {
		t.Fatalf("final versions %+v", vs)
	}
	// One pending extension, in the store and in the database.
	if _, err := f.st.CreateExtensionRequest(id, recs[0].ID, f.u, "2027-02-10", "集計中"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateExtensionRequest(id, recs[0].ID, f.u, "2027-02-11", "再送"); !errors.Is(err, ErrExtensionPending) {
		t.Fatalf("second pending extension %v", err)
	}
	if _, err := f.st.db.Exec(`INSERT INTO extension_requests(case_id,case_recipient_id,requested_deadline,reason)
		VALUES(?,?,?,?)`, id, recs[0].ID, "2027-02-12", "直接"); err == nil {
		t.Fatal("unique index let a second pending request in")
	}
	// The same creation form twice is one case and one audit row.
	nc := NewCase{Kind: model.CaseKindInternal, Title: "一度だけ", SenderOrgID: f.a, OwnerOrgID: f.a,
		OwnerUserID: f.u, Status: model.CaseDraft, RecipientOrg: []int64{f.b}}
	first, created, err := f.st.CreateCaseAuditedOnce(nc, f.u, "作成", "token-1")
	if err != nil || !created {
		t.Fatalf("first creation %d %v %v", first, created, err)
	}
	again, created, err := f.st.CreateCaseAuditedOnce(nc, f.u, "作成", "token-1")
	if err != nil || created || again != first {
		t.Fatalf("repeated creation %d/%d created=%v err=%v", again, first, created, err)
	}
	if logs, _ := f.st.ListAuditForCase(first); len(logs) != 1 {
		t.Fatalf("creation audit rows %+v", logs)
	}
	// A different form is a different case.
	if other, created, _ := f.st.CreateCaseAuditedOnce(nc, f.u, "作成", "token-2"); !created || other == first {
		t.Fatalf("second form %d created=%v", other, created)
	}
}

func TestExtensionDuplicatesSurviveMigration(t *testing.T) {
	path := legacySchemaDB(t, "0026_retention_archive.sql")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO organizations(id,name,code) VALUES(1,'a','a'),(2,'b','b')`,
		`INSERT INTO cases(id,direction,kind,title,sender_org_id,owner_org_id,status) VALUES(1,'outgoing','internal','照会',1,1,'sent')`,
		`INSERT INTO case_recipients(id,case_id,org_id,status) VALUES(1,1,2,'sent')`,
		`INSERT INTO extension_requests(id,case_id,case_recipient_id,requested_deadline,reason) VALUES
			(1,1,1,'2027-02-10','最初'),(2,1,1,'2027-02-11','重複'),(3,1,1,'2027-02-12','重複2')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rows, err := st.db.Query(`SELECT id,status,reason,decision_note FROM extension_requests ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var id int64
		var status, reason, note string
		if err := rows.Scan(&id, &status, &reason, &note); err != nil {
			t.Fatal(err)
		}
		got = append(got, status+"/"+reason)
		if id > 1 && note == "" {
			t.Fatalf("closed duplicate %d has no note", id)
		}
	}
	want := []string{"requested/最初", "rejected/重複", "rejected/重複2"}
	if len(got) != len(want) {
		t.Fatalf("records lost %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("migrated extensions %v, want %v", got, want)
		}
	}
	var audits int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action='case.extension_duplicate_closed'`).Scan(&audits); err != nil || audits != 2 {
		t.Fatalf("migration audit rows %d %v", audits, err)
	}
}

func TestPingWhilePoolExhausted(t *testing.T) {
	st := newProductionTestStore(t) // the production 24-connection pool
	ctx, cancelAll := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelAll()
	var conns []*sql.Conn
	for i := 0; i < 24; i++ {
		c, err := st.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := st.Ping(pingCtx); err != nil {
		t.Fatalf("health ping queued behind the pool: %v", err)
	}
}
