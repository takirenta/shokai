package store

import (
	"errors"
	"os"
	"testing"
	"time"

	"shokai/internal/model"
)

// Retention / hold / archive (0026): authority, candidates, holds
// blocking archive and purge, daily-work exclusion with explicit
// search, and read-only store mutators.

func retentionCase(t *testing.T, st *Store, w *accWorld, title, status string) int64 {
	t.Helper()
	id, err := st.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: title,
		SenderOrgID: w.org["a"], OwnerOrgID: w.org["a"], OwnerUserID: w.user["a"],
		Status: status, Deadline: "2026-12-20", ResponseMethod: model.ResponseFile,
		RecipientOrg: []int64{w.org["b"]}})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRetentionTransitionsCandidatesAndAudit(t *testing.T) {
	st := newTestStore(t)
	w := newAccWorld(t, st)
	viewer, err := st.CreateUser(w.org["a"], "閲覧", "viewer@x.jp", model.RoleViewer, "x", false)
	if err != nil {
		t.Fatal(err)
	}
	id := retentionCase(t, st, w, "保持対象の照会", model.CaseSent)

	// Authority: recipient unit, another unit's administrator and a
	// viewer of the own unit are all refused in the store.
	for _, actor := range []int64{w.user["b"], w.user["d"], viewer} {
		if err := st.SetRetentionReviewDate(actor, id, "2026-04-01"); !errors.Is(err, ErrRetentionAuthority) {
			t.Errorf("actor %d set date: %v, want authority error", actor, err)
		}
	}
	if err := st.SetRetentionReviewDate(w.user["a"], id, "2026-02-30"); !errors.Is(err, ErrInvalidRetention) {
		t.Errorf("impossible date: %v", err)
	}
	if err := st.ArchiveCase(w.user["a"], id); !errors.Is(err, ErrCaseNotTerminal) {
		t.Errorf("open case archive: %v", err)
	}
	if err := st.SetRetentionReviewDate(w.user["a"], id, "2026-04-01"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateCaseStatus(id, model.CaseClosed); err != nil {
		t.Fatal(err)
	}
	// A closed case with no date and another unit's due case never
	// enter this unit's list.
	retentionCase(t, st, w, "日付なし", model.CaseClosed)
	other, err := st.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: "他部署の案件",
		SenderOrgID: w.org["b"], OwnerOrgID: w.org["b"], Status: model.CaseClosed,
		ResponseMethod: model.ResponseFile, RecipientOrg: []int64{w.org["c"]}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetRetentionReviewDate(w.user["b"], other, "2026-01-01"); err != nil {
		t.Fatal(err)
	}

	if err := st.PlaceCaseHold(w.user["a"], id, model.HoldLegal, "  "); !errors.Is(err, ErrInvalidRetention) {
		t.Errorf("hold without reason: %v", err)
	}
	if err := st.PlaceCaseHold(w.user["a"], id, model.HoldLegal, "係争の証拠保全"); err != nil {
		t.Fatal(err)
	}
	if err := st.PlaceCaseHold(w.user["a"], id, model.HoldAdministrative, "二つ目"); !errors.Is(err, ErrCaseHeld) {
		t.Errorf("second hold: %v", err)
	}
	if err := st.ArchiveCase(w.user["a"], id); !errors.Is(err, ErrCaseHeld) {
		t.Errorf("held archive: %v", err)
	}
	if got, _ := st.ListArchiveCandidates(w.org["a"], 2026); len(got) != 0 {
		t.Errorf("held candidates = %d, want 0", len(got))
	}
	if err := st.ReleaseCaseHold(w.user["a"], id); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.ListArchiveCandidates(w.org["a"], 2025); len(got) != 0 {
		t.Errorf("2025 candidates = %d, want 0", len(got))
	}
	for _, year := range []int{2026, 2027} { // leftovers stay listed
		got, err := st.ListArchiveCandidates(w.org["a"], year)
		if err != nil || len(got) != 1 || got[0].ID != id {
			t.Errorf("%d candidates = %+v, %v", year, got, err)
		}
	}

	// Transition and audit commit together: a failing audit insert
	// rolls the archive back whole.
	if _, err := st.db.Exec(`CREATE TRIGGER fail_archive_audit BEFORE INSERT ON audit_log
		WHEN NEW.action = 'case.archive' BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		t.Fatal(err)
	}
	if err := st.ArchiveCase(w.user["a"], id); err == nil {
		t.Fatal("archive with failing audit succeeded")
	}
	if c, _ := st.GetCase(id); c.IsArchived() {
		t.Fatal("archive survived its audit failure")
	}
	if _, err := st.db.Exec(`DROP TRIGGER fail_archive_audit`); err != nil {
		t.Fatal(err)
	}
	if err := st.ArchiveCase(w.user["a"], id); err != nil {
		t.Fatal(err)
	}
	year := time.Now().In(time.FixedZone("JST", 9*60*60)).Year()
	if got, _ := st.ListArchivedCases(w.org["a"], year); len(got) != 1 || got[0].ID != id {
		t.Errorf("archived %d = %+v", year, got)
	}
	if got, _ := st.ListArchivedCases(w.org["b"], year); len(got) != 0 {
		t.Errorf("other unit archived = %d", len(got))
	}
	// A hold can be placed on an archived case, and unarchiving
	// keeps it.
	if err := st.PlaceCaseHold(w.user["a"], id, model.HoldAdministrative, "監査対応"); err != nil {
		t.Fatal(err)
	}
	if err := st.UnarchiveCase(w.user["a"], id); err != nil {
		t.Fatal(err)
	}
	if c, _ := st.GetCase(id); c.IsArchived() || !c.HasHold() || c.HoldReason != "監査対応" {
		t.Errorf("after unarchive = %+v", c)
	}
	for action, want := range map[string]int{
		"case.retention_review": 1, "case.hold_place": 2, "case.hold_release": 1,
		"case.archive": 1, "case.unarchive": 1,
	} {
		var n int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE entity_type='case' AND entity_id=? AND action=?`,
			id, action).Scan(&n); err != nil || n != want {
			t.Errorf("audit %s = %d (%v), want %d", action, n, err, want)
		}
	}
}

func TestArchivedSearchDailyWorkAndReadOnly(t *testing.T) {
	st := newTestStore(t)
	w := newAccWorld(t, st)
	id := retentionCase(t, st, w, "古い環境調査アーカイブ", model.CaseClosed)
	recs, _ := st.ListRecipients(id)
	if err := st.ArchiveCase(w.user["a"], id); err != nil {
		t.Fatal(err)
	}
	search := func(f CaseFilter) int {
		got, err := st.SearchCases(f, w.org["a"], w.user["a"])
		if err != nil {
			t.Fatal(err)
		}
		return len(got)
	}
	if n := search(CaseFilter{Query: "環境調査アーカイブ"}); n != 0 {
		t.Errorf("default search found archived: %d", n)
	}
	if n := search(CaseFilter{Query: "環境調査アーカイブ", Archived: "only"}); n != 1 {
		t.Errorf("archived-only keyword search = %d, want 1", n)
	}
	if n := search(CaseFilter{Archived: "all"}); n != 1 {
		t.Errorf("all = %d, want 1", n)
	}
	if got, _ := st.ListCases("", w.org["a"], w.user["a"]); len(got) != 1 {
		t.Errorf("full-export ListCases = %d, want the archived case", len(got))
	}
	// Still readable by the recipient unit, still invisible outside.
	if _, err := st.GetCaseVisible(id, w.org["b"], w.user["b"]); err != nil {
		t.Errorf("recipient read archived: %v", err)
	}
	if _, err := st.GetCaseVisible(id, w.org["d"], w.user["d"]); err == nil {
		t.Error("another unit's administrator read the archived case")
	}

	// Store mutators refuse content writes.
	writes := map[string]func() error{
		"comment":      func() error { _, e := st.AddComment(id, w.user["a"], "x"); return e },
		"thread":       func() error { _, e := st.AddAssignmentComment(id, recs[0].ID, w.user["a"], "x"); return e },
		"status":       func() error { return st.UpdateCaseStatus(id, model.CaseSent) },
		"owner":        func() error { return st.SetCaseOwner(id, w.user["a"]) },
		"watcher":      func() error { _, e := st.AddWatcher(id, w.user["c"], w.user["a"]); return e },
		"recipient":    func() error { return st.UpdateRecipientStatus(recs[0].ID, model.RecipientDone) },
		"reminder":     func() error { _, e := st.AddReminder(recs[0].ID, w.user["a"], "mail", ""); return e },
		"attachment":   func() error { _, e := st.CreateAttachment(model.Attachment{CaseID: id}); return e },
		"deadline":     func() error { _, e := st.ChangeDeadlineWithTime(id, "2027-01-01", "", w.user["a"], "x"); return e },
		"next edition": func() error { _, e := st.CreateNextEdition(id, w.user["a"]); return e },
		"review date":  func() error { return st.SetRetentionReviewDate(w.user["a"], id, "2030-01-01") },
		"submission": func() error {
			_, e := st.CreateSubmission(recs[0].ID, w.user["b"], "", false, nil,
				[]model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{Location: "https://example.jp/x"}}})
			return e
		},
	}
	for name, fn := range writes {
		if err := fn(); !errors.Is(err, ErrCaseArchived) {
			t.Errorf("archived %s: %v, want ErrCaseArchived", name, err)
		}
	}
	// Duplication reads the source and writes only a new draft.
	copyID, err := st.DuplicateCase(id, w.user["a"])
	if err != nil {
		t.Fatalf("duplicate archived: %v", err)
	}
	if c, _ := st.GetCase(copyID); c.IsArchived() || c.RetentionReviewDate != "" || c.HasHold() {
		t.Errorf("copy inherited retention state: %+v", c)
	}

	if err := st.UpdateCaseStatus(copyID, model.CaseClosed); err != nil {
		t.Fatal(err)
	}
	// Direct daily-work queries exclude archived even if a row were
	// somehow open and archived (the transitions never make one):
	// dashboard, reminders, calendar, handover, periodic prompts.
	open := retentionCase(t, st, w, "開いたままの防御確認", model.CaseSent)
	if _, err := st.db.Exec(`UPDATE cases SET archived_at = ?, cadence = 'annual', is_periodic = 1,
		deadline = '2025-12-20' WHERE id = ?`, Now(), open); err != nil {
		t.Fatal(err)
	}
	if got, total, _ := st.ListSentProgress(w.org["a"]); total != 0 || len(got) != 0 {
		t.Errorf("dashboard progress = %d/%d", len(got), total)
	}
	if got, total, _ := st.ListActionWaiting(w.org["b"]); total != 0 || len(got) != 0 {
		t.Errorf("action waiting = %d/%d", len(got), total)
	}
	if got, _ := st.ListReminderTargets(w.org["a"], "2027-01-01"); len(got) != 0 {
		t.Errorf("reminders = %d", len(got))
	}
	user, _ := st.GetUser(w.user["a"])
	if got, _ := st.CalendarEvents(CalendarUnit, user); len(got) != 0 {
		t.Errorf("calendar = %d", len(got))
	}
	if h, _ := st.HandoverLists(w.org["a"], 0, "2026-12-11"); len(h.All()) != 0 {
		t.Errorf("handover = %d", len(h.All()))
	}
	if got, _ := st.ListPeriodicDue(w.org["a"], time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)); len(got) != 0 {
		t.Errorf("periodic due = %d", len(got))
	}
}

func TestHoldBlocksPurgeHidden(t *testing.T) {
	st := newProductionTestStore(t) // purge subject: see testdb_test.go
	w := newAccWorld(t, st)
	caseID, recs := w.caseTo(t, st, "a", "b")
	path := writeBytes(t, st, caseID, "storage-held", "HELD-BYTES")
	sub, err := st.CreateSubmission(recs["b"].ID, w.user["b"], "", false,
		[]model.SubmissionFile{{FileName: "secret.xlsx", StorageName: "storage-held", Size: 10}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	commentID, err := st.AddComment(caseID, w.user["a"], "伏せる本文")
	if err != nil {
		t.Fatal(err)
	}
	admin := w.user["d"]
	if _, err := st.HideAccidentItem(admin, AccidentSubmissionFile, sub.Files[0].ID, caseID, "personal_data"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.HideAccidentItem(admin, AccidentComment, commentID, caseID, "personal_data"); err != nil {
		t.Fatal(err)
	}
	if err := st.PlaceCaseHold(w.user["a"], caseID, model.HoldLegal, "証拠保全"); err != nil {
		t.Fatal(err)
	}
	if f, c, _ := st.HiddenItemCounts(); f != 0 || c != 0 {
		t.Errorf("held counts = %d/%d, want 0/0", f, c)
	}
	rep, err := st.PurgeHiddenItems()
	if err != nil {
		t.Fatal(err)
	}
	if rep.FileRowsPurged != 0 || rep.CommentsPurged != 0 || rep.SkippedHold != 2 {
		t.Errorf("held purge = %+v", rep)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("held bytes were unlinked: %v", err)
	}
	var body string
	if err := st.db.QueryRow(`SELECT body FROM comments WHERE id = ?`, commentID).Scan(&body); err != nil || body == "" {
		t.Errorf("held comment body = %q, %v", body, err)
	}
	// Released, the ordinary purge works again.
	if err := st.ReleaseCaseHold(w.user["a"], caseID); err != nil {
		t.Fatal(err)
	}
	rep, err = st.PurgeHiddenItems()
	if err != nil || rep.FileRowsPurged != 1 || rep.CommentsPurged != 1 {
		t.Errorf("released purge = %+v, %v", rep, err)
	}
}
