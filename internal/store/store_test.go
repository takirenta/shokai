package store

import (
	"path/filepath"
	"testing"

	"shokai/internal/model"
)

// newTestStore opens a store on a throwaway database file with all
// migrations applied.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// fixture is a small organization/user/case world shared by the
// store tests: a sender organization, a recipient organization and
// an uninvolved organization, one user each, and one outgoing case
// from sender to recipient.
type fixture struct {
	senderOrg, recipientOrg, outsiderOrg    int64
	senderUser, recipientUser, outsiderUser int64
	caseID                                  int64
	recipientRowID                          int64 // recipient org's assignment row
	questionID                              int64
}

func newFixture(t *testing.T, st *Store, status string) fixture {
	t.Helper()
	var f fixture
	var err error
	if f.senderOrg, err = st.CreateOrganization("発出県庁", "sender"); err != nil {
		t.Fatalf("CreateOrganization(sender): %v", err)
	}
	if f.recipientOrg, err = st.CreateOrganization("回答市", "recipient"); err != nil {
		t.Fatalf("CreateOrganization(recipient): %v", err)
	}
	if f.outsiderOrg, err = st.CreateOrganization("無関係団体", "outsider"); err != nil {
		t.Fatalf("CreateOrganization(outsider): %v", err)
	}
	if f.senderUser, err = st.CreateUser(f.senderOrg, "発出 太郎", "sender@example.jp", model.RoleSender, "x", false); err != nil {
		t.Fatalf("CreateUser(sender): %v", err)
	}
	if f.recipientUser, err = st.CreateUser(f.recipientOrg, "回答 花子", "recipient@example.jp", model.RoleResponder, "x", false); err != nil {
		t.Fatalf("CreateUser(recipient): %v", err)
	}
	if f.outsiderUser, err = st.CreateUser(f.outsiderOrg, "第三 次郎", "outsider@example.jp", model.RoleViewer, "x", false); err != nil {
		t.Fatalf("CreateUser(outsider): %v", err)
	}
	f.caseID, err = st.CreateCase(NewCase{
		Direction:   model.DirectionOutgoing,
		Title:       "テスト照会",
		Description: "テスト用の案件です",
		SenderOrgID: f.senderOrg,
		OwnerUserID: f.senderUser,
		Deadline:    "2026-12-31",
		Status:      status,
		Questions: []model.Question{
			{Label: "取組の有無", Type: model.QuestionText, Required: true},
		},
		RecipientOrg: []int64{f.recipientOrg},
	})
	if err != nil {
		t.Fatalf("CreateCase: %v", err)
	}
	recips, err := st.ListRecipients(f.caseID)
	if err != nil {
		t.Fatalf("ListRecipients: %v", err)
	}
	if len(recips) != 1 {
		t.Fatalf("ListRecipients returned %d rows, want 1", len(recips))
	}
	f.recipientRowID = recips[0].ID
	qs, err := st.ListQuestions(f.caseID)
	if err != nil {
		t.Fatalf("ListQuestions: %v", err)
	}
	if len(qs) != 1 {
		t.Fatalf("ListQuestions returned %d rows, want 1", len(qs))
	}
	f.questionID = qs[0].ID
	return f
}

func TestCreateCaseRecipientInitialStatuses(t *testing.T) {
	st := newTestStore(t)

	// A sent case addresses its recipients as 送付済.
	f := newFixture(t, st, model.CaseSent)
	recips, err := st.ListRecipients(f.caseID)
	if err != nil {
		t.Fatalf("ListRecipients: %v", err)
	}
	if recips[0].Status != model.RecipientSent {
		t.Errorf("sent case recipient status = %q, want %q", recips[0].Status, model.RecipientSent)
	}
	if recips[0].OrgName != "回答市" {
		t.Errorf("recipient OrgName = %q, want 回答市", recips[0].OrgName)
	}

	// A draft case keeps its recipients at 未送付.
	draftID, err := st.CreateCase(NewCase{
		Direction:    model.DirectionOutgoing,
		Title:        "下書き照会",
		SenderOrgID:  f.senderOrg,
		Status:       model.CaseDraft,
		RecipientOrg: []int64{f.recipientOrg, f.outsiderOrg},
	})
	if err != nil {
		t.Fatalf("CreateCase(draft): %v", err)
	}
	draftRecips, err := st.ListRecipients(draftID)
	if err != nil {
		t.Fatalf("ListRecipients(draft): %v", err)
	}
	if len(draftRecips) != 2 {
		t.Fatalf("draft case recipients = %d, want 2", len(draftRecips))
	}
	for _, r := range draftRecips {
		if r.Status != model.RecipientNotSent {
			t.Errorf("draft case recipient status = %q, want %q", r.Status, model.RecipientNotSent)
		}
	}
}

func TestRecipientStatusTransitions(t *testing.T) {
	st := newTestStore(t)
	f := newFixture(t, st, model.CaseSent)

	if err := st.UpdateRecipientStatus(f.recipientRowID, model.RecipientAnswered); err != nil {
		t.Fatalf("UpdateRecipientStatus: %v", err)
	}
	r, err := st.GetRecipient(f.recipientRowID)
	if err != nil {
		t.Fatalf("GetRecipient: %v", err)
	}
	if r.Status != model.RecipientAnswered {
		t.Errorf("status = %q, want %q", r.Status, model.RecipientAnswered)
	}
	if r.RespondedAt == "" {
		t.Error("RespondedAt is empty after answering; want it stamped")
	}

	// Progress counters on the case reflect the answer.
	c, err := st.GetCase(f.caseID)
	if err != nil {
		t.Fatalf("GetCase: %v", err)
	}
	if c.RecipientTotal != 1 || c.RecipientDone != 1 {
		t.Errorf("progress = %d/%d, want 1/1", c.RecipientDone, c.RecipientTotal)
	}
}

func TestVisibilityPredicate(t *testing.T) {
	st := newTestStore(t)
	f := newFixture(t, st, model.CaseSent)

	// The sender organization and the recipient organization see
	// the case; the uninvolved organization does not.
	for _, tc := range []struct {
		name   string
		orgID  int64
		userID int64
		want   bool
	}{
		{"sender org", f.senderOrg, f.senderUser, true},
		{"recipient org", f.recipientOrg, f.recipientUser, true},
		{"uninvolved org", f.outsiderOrg, f.outsiderUser, false},
	} {
		got, err := st.CaseVisibleTo(f.caseID, tc.orgID, tc.userID)
		if err != nil {
			t.Fatalf("CaseVisibleTo(%s): %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("CaseVisibleTo(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	// An invisible case is indistinguishable from a nonexistent one.
	if _, err := st.GetCaseVisible(f.caseID, f.outsiderOrg, f.outsiderUser); err != ErrNotFound {
		t.Errorf("GetCaseVisible(outsider) error = %v, want ErrNotFound", err)
	}
	if _, err := st.GetCaseVisible(999999, f.senderOrg, f.senderUser); err != ErrNotFound {
		t.Errorf("GetCaseVisible(nonexistent) error = %v, want ErrNotFound", err)
	}

	// List views apply the same rule.
	cases, err := st.ListCases("", f.outsiderOrg, f.outsiderUser)
	if err != nil {
		t.Fatalf("ListCases(outsider): %v", err)
	}
	if len(cases) != 0 {
		t.Errorf("ListCases(outsider) returned %d cases, want 0", len(cases))
	}
	cases, err = st.ListCases("", f.recipientOrg, f.recipientUser)
	if err != nil {
		t.Fatalf("ListCases(recipient): %v", err)
	}
	if len(cases) != 1 || cases[0].ID != f.caseID {
		t.Errorf("ListCases(recipient) = %v, want exactly the fixture case", cases)
	}
}

func TestWatcherVisibility(t *testing.T) {
	st := newTestStore(t)
	f := newFixture(t, st, model.CaseSent)

	// Before registration the outsider cannot see the case even
	// through the read predicate.
	if _, err := st.GetCaseVisible(f.caseID, f.outsiderOrg, f.outsiderUser); err != ErrNotFound {
		t.Fatalf("precondition: GetCaseVisible(outsider) error = %v, want ErrNotFound", err)
	}

	added, err := st.AddWatcher(f.caseID, f.outsiderUser, f.senderUser)
	if err != nil {
		t.Fatalf("AddWatcher: %v", err)
	}
	if !added {
		t.Fatal("AddWatcher reported added = false for a new watcher")
	}

	// A watcher gains READ visibility (C-09)…
	if _, err := st.GetCaseVisible(f.caseID, f.outsiderOrg, f.outsiderUser); err != nil {
		t.Errorf("GetCaseVisible(watcher) error = %v, want nil", err)
	}
	cases, err := st.ListCases("", f.outsiderOrg, f.outsiderUser)
	if err != nil {
		t.Fatalf("ListCases(watcher): %v", err)
	}
	if len(cases) != 1 {
		t.Errorf("ListCases(watcher) returned %d cases, want 1", len(cases))
	}

	// …but NOT the organization-involvement predicate used by write
	// paths: watching alone must not make the case writable.
	if _, err := st.GetCaseInvolved(f.caseID, f.outsiderOrg); err != ErrNotFound {
		t.Errorf("GetCaseInvolved(watcher's org) error = %v, want ErrNotFound", err)
	}
}

func TestDraftAnswerPrivacy(t *testing.T) {
	st := newTestStore(t)
	f := newFixture(t, st, model.CaseSent)

	// The recipient saves a draft. Nothing is submitted yet.
	if err := st.SaveDraftAnswers(f.recipientRowID, map[int64]string{f.questionID: "下書きの回答"}); err != nil {
		t.Fatalf("SaveDraftAnswers: %v", err)
	}

	// The aggregation-facing query (submitted answers only) must
	// not expose the draft: no row may carry the draft text, and
	// the submitted value stays empty.
	submitted, err := st.CaseAnswers(f.caseID)
	if err != nil {
		t.Fatalf("CaseAnswers: %v", err)
	}
	for _, a := range submitted {
		if a.Value != "" {
			t.Errorf("CaseAnswers exposed value %q before submission", a.Value)
		}
		if a.HasDraft || a.DraftValue != "" {
			t.Errorf("CaseAnswers leaked draft state (HasDraft=%v, DraftValue=%q)", a.HasDraft, a.DraftValue)
		}
	}

	// The answering organization's own rows do carry the draft.
	own, err := st.AnswerRowsByRecipient(f.recipientRowID)
	if err != nil {
		t.Fatalf("AnswerRowsByRecipient: %v", err)
	}
	if len(own) != 1 {
		t.Fatalf("AnswerRowsByRecipient returned %d rows, want 1", len(own))
	}
	if !own[0].HasDraft || own[0].DraftValue != "下書きの回答" {
		t.Errorf("own row draft = (HasDraft=%v, %q), want (true, 下書きの回答)", own[0].HasDraft, own[0].DraftValue)
	}
	if own[0].Value != "" {
		t.Errorf("own row submitted value = %q before submission, want empty", own[0].Value)
	}

	// The drafts map (used by the owning org's own export) sees it.
	drafts, err := st.CaseDraftAnswers(f.caseID)
	if err != nil {
		t.Fatalf("CaseDraftAnswers: %v", err)
	}
	if drafts[f.recipientRowID][f.questionID] != "下書きの回答" {
		t.Errorf("CaseDraftAnswers = %v, want the draft under the recipient/question", drafts)
	}

	// Submission promotes the value and clears the draft.
	if err := st.SubmitAnswers(f.recipientRowID, map[int64]string{f.questionID: "正式な回答"}); err != nil {
		t.Fatalf("SubmitAnswers: %v", err)
	}
	submitted, err = st.CaseAnswers(f.caseID)
	if err != nil {
		t.Fatalf("CaseAnswers after submit: %v", err)
	}
	if len(submitted) != 1 || submitted[0].Value != "正式な回答" {
		t.Errorf("CaseAnswers after submit = %v, want one row with 正式な回答", submitted)
	}
	own, err = st.AnswerRowsByRecipient(f.recipientRowID)
	if err != nil {
		t.Fatalf("AnswerRowsByRecipient after submit: %v", err)
	}
	if len(own) != 1 || own[0].HasDraft {
		t.Errorf("draft still present after submission: %+v", own)
	}
}

func TestAuditLogWrites(t *testing.T) {
	st := newTestStore(t)
	f := newFixture(t, st, model.CaseSent)

	if err := st.Audit(f.senderUser, "case.create", "case", f.caseID, "案件を作成"); err != nil {
		t.Fatalf("Audit: %v", err)
	}
	if err := st.Audit(0, "system.note", "case", f.caseID, "システム記録"); err != nil {
		t.Fatalf("Audit(system): %v", err)
	}

	entries, err := st.ListAuditForCase(f.caseID)
	if err != nil {
		t.Fatalf("ListAuditForCase: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("ListAuditForCase returned %d entries, want 2", len(entries))
	}
	if entries[0].Action != "case.create" || entries[0].ActorName != "発出 太郎" {
		t.Errorf("first entry = %+v, want action case.create by 発出 太郎", entries[0])
	}
	if entries[1].ActorUserID != 0 {
		t.Errorf("system entry ActorUserID = %d, want 0", entries[1].ActorUserID)
	}

	all, err := st.ListAudit(10)
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(all) != 2 {
		t.Errorf("ListAudit returned %d entries, want 2", len(all))
	}
}

func TestSessionLifecycle(t *testing.T) {
	st := newTestStore(t)
	orgID, err := st.CreateOrganization("セッション組織", "sess")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	userID, err := st.CreateUser(orgID, "セッション利用者", "sess@example.jp", model.RoleResponder, "hash", false)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	sess, err := st.CreateSession(userID)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if sess.ID == "" || sess.CSRFToken == "" {
		t.Error("session ID or CSRF token is empty")
	}
	got, err := st.GetSession(sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got.UserID != userID || got.CSRFToken != sess.CSRFToken {
		t.Errorf("GetSession = %+v, want user %d with the issued CSRF token", got, userID)
	}

	// A second session for the same user gets a distinct ID.
	sess2, err := st.CreateSession(userID)
	if err != nil {
		t.Fatalf("CreateSession(2): %v", err)
	}
	if sess2.ID == sess.ID {
		t.Error("two sessions share an ID")
	}

	// Dropping all of a user's sessions invalidates both (the
	// login-reissue / password-change path).
	if err := st.DeleteSessionsForUser(userID, ""); err != nil {
		t.Fatalf("DeleteSessionsForUser: %v", err)
	}
	if _, err := st.GetSession(sess.ID); err == nil {
		t.Error("GetSession after DeleteSessionsForUser succeeded, want error")
	}
	if _, err := st.GetSession(sess2.ID); err == nil {
		t.Error("GetSession(2) after DeleteSessionsForUser succeeded, want error")
	}

	// Single-session delete (logout path).
	sess3, err := st.CreateSession(userID)
	if err != nil {
		t.Fatalf("CreateSession(3): %v", err)
	}
	if err := st.DeleteSession(sess3.ID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := st.GetSession(sess3.ID); err == nil {
		t.Error("GetSession after DeleteSession succeeded, want error")
	}
}

// TestQuestionDefinitionRoundTrip covers the Q-01/Q-02/Q-03
// definition model (migration 0011): the new question types and
// definition settings survive CreateCase → ListQuestions, and the
// ID-based ReplaceQuestions of the edit screen preserves them.
func TestQuestionDefinitionRoundTrip(t *testing.T) {
	st := newTestStore(t)
	f := newFixture(t, st, model.CaseDraft)

	want := model.Question{
		Label: "予算額", Type: model.QuestionAmount, Required: true,
		Section: "取組状況", HelpText: "合計を記入", Example: "1,500,000",
		DecimalPlaces: -1, MinValue: "0", MaxValue: "100000000",
	}
	id, err := st.CreateCase(NewCase{
		Direction: model.DirectionOutgoing, Title: "定義テスト", SenderOrgID: f.senderOrg,
		OwnerUserID: f.senderUser, Status: model.CaseDraft,
		Questions: []model.Question{
			want,
			{Label: "取組", Type: model.QuestionSelectMulti, Options: "甲\n乙", Section: "取組状況", DecimalPlaces: -1},
			{Label: "開始日", Type: model.QuestionDate, DecimalPlaces: -1},
			{Label: "削減量", Type: model.QuestionNumber, Unit: "トン", DecimalPlaces: 1, MinValue: "0"},
		},
		RecipientOrg: []int64{f.recipientOrg},
	})
	if err != nil {
		t.Fatalf("CreateCase: %v", err)
	}
	_ = id
	qs, err := st.ListQuestions(id)
	if err != nil {
		t.Fatalf("ListQuestions: %v", err)
	}
	if len(qs) != 4 {
		t.Fatalf("ListQuestions returned %d rows, want 4", len(qs))
	}
	got := qs[0]
	if got.Type != model.QuestionAmount || got.Section != want.Section ||
		got.HelpText != want.HelpText || got.Example != want.Example ||
		got.MinValue != want.MinValue || got.MaxValue != want.MaxValue || !got.Required {
		t.Errorf("amount question round-trip mismatch: %+v", got)
	}
	if qs[1].Type != model.QuestionSelectMulti || qs[2].Type != model.QuestionDate {
		t.Errorf("new types not stored: %q, %q", qs[1].Type, qs[2].Type)
	}
	if qs[3].Unit != "トン" || qs[3].DecimalPlaces != 1 {
		t.Errorf("number settings not stored: unit=%q decimals=%d", qs[3].Unit, qs[3].DecimalPlaces)
	}

	// Editing through ReplaceQuestions (by ID) keeps the fields and
	// applies changes.
	edited := qs[3]
	edited.MinValue = "10"
	edits := make([]QuestionEdit, len(qs))
	for i, q := range qs {
		edits[i] = QuestionEdit{ID: q.ID, Question: q}
	}
	edits[3].Question = edited
	if err := st.ReplaceQuestions(id, edits); err != nil {
		t.Fatalf("ReplaceQuestions: %v", err)
	}
	qs2, err := st.ListQuestions(id)
	if err != nil {
		t.Fatalf("ListQuestions after edit: %v", err)
	}
	if qs2[3].MinValue != "10" || qs2[3].Unit != "トン" || qs2[3].DecimalPlaces != 1 {
		t.Errorf("edit did not preserve/apply definition fields: %+v", qs2[3])
	}
	if qs2[0].Type != model.QuestionAmount || qs2[0].Example != want.Example {
		t.Errorf("untouched question lost fields after edit: %+v", qs2[0])
	}
}

func TestListAllCaseCommentsExcludesPrivateThreads(t *testing.T) {
	st := newTestStore(t)
	f := newFixture(t, st, model.CaseSent)

	if _, err := st.AddComment(f.caseID, f.senderUser, "案件全体のコメント"); err != nil {
		t.Fatalf("AddComment: %v", err)
	}
	if _, err := st.AddAssignmentComment(f.caseID, f.recipientRowID, f.recipientUser, "当事者だけの質疑"); err != nil {
		t.Fatalf("AddAssignmentComment: %v", err)
	}

	comments, err := st.ListAllCaseComments()
	if err != nil {
		t.Fatalf("ListAllCaseComments: %v", err)
	}
	if len(comments) != 1 || comments[0].Body != "案件全体のコメント" {
		t.Fatalf("ListAllCaseComments = %+v, want only the case-level comment", comments)
	}
}
