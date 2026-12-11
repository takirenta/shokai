package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shokai/internal/model"
)

func TestAuditFixDraftAuditNotifications(t *testing.T) {
	st := newTestStore(t)
	f := newFixture(t, st, model.CaseDraft)
	if _, err := st.GetCaseVisible(f.caseID, f.recipientOrg, f.recipientUser); err == nil {
		t.Fatal("draft visible to recipient")
	}
	if _, err := st.GetCaseInvolved(f.caseID, f.recipientOrg); err == nil {
		t.Fatal("draft writable by recipient")
	}
	if _, err := st.AddWatcher(f.caseID, f.outsiderUser, f.senderUser); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetCaseVisible(f.caseID, f.outsiderOrg, f.outsiderUser); err != nil {
		t.Fatal("watcher lost draft read")
	}
	if cases, _ := st.SearchCases(CaseFilter{Query: "テスト照会"}, f.recipientOrg, f.recipientUser); len(cases) != 0 {
		t.Fatal("draft in search")
	}
	_ = st.Audit(f.senderUser, "case.status", "case", f.caseID, "秘密の件名")
	_ = st.Audit(0, "system.test", "export", 0, "system row")
	entries, _, _ := st.ListAuditFiltered(AuditFilter{ViewerOrgID: f.recipientOrg, ViewerUserID: f.recipientUser}, 0, 0)
	for _, e := range entries {
		if strings.Contains(e.Detail, "秘密") {
			t.Fatal("invisible audit")
		}
	}
	if id, _ := st.CaseIDByUIDVisible((model.Case{ID: f.caseID}).UID(), f.recipientOrg, f.recipientUser); id != 0 {
		t.Fatal("UID probe")
	}
	// Notifications: viewer and draft recipient get none.
	_ = st.NotifyUsers([]int64{f.recipientUser, f.outsiderUser, f.senderUser}, f.caseID, "x", "秘密通知")
	if n, _ := st.ListNotifications(f.recipientUser, 10); len(n) != 0 {
		t.Fatal("draft recipient notified")
	}
	if n, _ := st.ListNotifications(f.outsiderUser, 10); len(n) != 0 {
		t.Fatal("viewer notified")
	}
	if _, err := st.db.Exec(`UPDATE users SET org_id=? WHERE id=?`, f.outsiderOrg, f.senderUser); err != nil {
		t.Fatal(err)
	}
	n, _ := st.ListNotifications(f.senderUser, 10)
	if len(n) != 1 || n[0].CaseID != 0 || n[0].CaseTitle != "" || strings.Contains(n[0].Body, "秘密") {
		t.Fatalf("old notification not masked %+v", n)
	}
}

func TestAuditFixLimitsCadenceCASGuard(t *testing.T) {
	if ValidateSearchQuery(strings.Repeat("あ", 501)) == nil || ValidateSearchQuery("a b c d e f g h i") == nil {
		t.Fatal("search limits")
	}
	if tab := readCSVTable([]byte(strings.Repeat("x,", 33)+"\n"), []string{"x"}); len(tab.fileErrors) == 0 {
		t.Fatal("csv columns")
	}
	st := newTestStore(t)
	f := newFixture(t, st, model.CaseSent)
	if err := st.UpdateCaseStatusFrom(f.caseID, model.CaseDraft, model.CaseClosed); err != ErrStatusChanged {
		t.Fatalf("CAS %v", err)
	}
	// Series with another owner
	other, _ := st.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: "他", SenderOrgID: f.recipientOrg, OwnerOrgID: f.recipientOrg, Status: model.CaseSent, RecipientOrg: []int64{f.senderOrg}})
	_, _ = st.db.Exec(`UPDATE cases SET series_id=?, cadence='monthly', is_periodic=1 WHERE id IN (?,?)`, f.caseID, f.caseID, other)
	if err := st.SetCadence(f.caseID, model.CadenceAnnual); err != ErrCadenceOtherOwner {
		t.Fatalf("cadence %v", err)
	}
	// Submission guard: expected version stale
	_, _ = st.db.Exec(`UPDATE cases SET file_handoff='reference' WHERE id=?`, f.caseID)
	link := model.SubmissionLink{ExternalFileReference: model.ExternalFileReference{Route: "email", DocumentNumber: "1", FileName: "a.csv"}}
	if _, err := st.CreateSubmissionRecordGuarded(f.recipientRowID, f.recipientUser, "", false, time.Time{}, "", nil, []model.SubmissionLink{link}, SubmissionGuard{ExpectedVersion: 3}); err != ErrSubmissionStale {
		t.Fatalf("guard %v", err)
	}
}

func TestAuditFixMigrationGapAndPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("db perm %o", fi.Mode().Perm())
	}
	_, _ = st.db.Exec(`DELETE FROM schema_migrations WHERE version=(SELECT MIN(version) FROM schema_migrations)`)
	st.Close()
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "欠落") {
		t.Fatalf("gap %v", err)
	}
}
