package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"shokai/internal/model"
)

// failAudit makes one audit action unwritable, the way a full disk
// or a damaged table would present to the write paths.
func failAudit(t *testing.T, st *Store, action string) func() {
	t.Helper()
	if _, err := st.db.Exec(`CREATE TRIGGER fail_audit_test BEFORE INSERT ON audit_log
		WHEN NEW.action = '` + action + `' BEGIN SELECT RAISE(ABORT, 'audit unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	return func() { _, _ = st.db.Exec(`DROP TRIGGER fail_audit_test`) }
}

// An audit failure rolls the whole change back on the key paths:
// case creation, case status (issue + recipients + 発出日 stamp),
// file submission, form submission and final submission.
func TestAuditFailureRollsBackKeyWrites(t *testing.T) {
	st := newTestStore(t)
	f := newFixture(t, st, model.CaseDraft)

	drop := failAudit(t, st, "case.create")
	if _, err := st.CreateCaseAudited(NewCase{Kind: model.CaseKindInternal, Title: "残ってはいけない",
		SenderOrgID: f.senderOrg, OwnerOrgID: f.senderOrg, OwnerUserID: f.senderUser,
		Status: model.CaseSent, RecipientOrg: []int64{f.recipientOrg}}, f.senderUser, "作成"); err == nil {
		t.Fatal("case create succeeded without its audit row")
	}
	drop()
	if n := countRows(t, st, `SELECT COUNT(*) FROM cases WHERE title='残ってはいけない'`); n != 0 {
		t.Fatal("unaudited case survived")
	}

	drop = failAudit(t, st, "case.status")
	change := CaseStatusChange{CaseID: f.caseID, From: model.CaseDraft, Status: model.CaseSent,
		ActorID: f.senderUser, Issue: true, StampSentDate: "2026-12-11", Detail: "発出"}
	if err := st.ChangeCaseStatusAudited(change); err == nil {
		t.Fatal("status change succeeded without its audit row")
	}
	drop()
	c, _ := st.GetCase(f.caseID)
	recs, _ := st.ListRecipients(f.caseID)
	if c.Status != model.CaseDraft || c.SentDate != "" || recs[0].Status != model.RecipientNotSent {
		t.Fatalf("unaudited issue survived: %+v %+v", c, recs[0])
	}
	if err := st.ChangeCaseStatusAudited(change); err != nil {
		t.Fatal(err)
	}
	c, _ = st.GetCase(f.caseID)
	recs, _ = st.ListRecipients(f.caseID)
	if c.Status != model.CaseSent || c.SentDate != "2026-12-11" || recs[0].Status != model.RecipientSent ||
		countRows(t, st, `SELECT COUNT(*) FROM audit_log WHERE action='case.status'`) != 1 {
		t.Fatalf("audited issue incomplete: %+v %+v", c, recs[0])
	}

	// Form submission (the fixture case has a question).
	drop = failAudit(t, st, "recipient.answer")
	audit := func(v model.FormSubmission) AuditRecord {
		return AuditRecord{ActorID: f.recipientUser, Action: "recipient.answer", EntityType: "case", EntityID: f.caseID, Detail: "提出"}
	}
	if _, err := st.SubmitFormAnswersAudited(f.recipientRowID, map[int64]string{f.questionID: "x"},
		FormSubmissionMeta{ActorID: f.recipientUser}, audit); err == nil {
		t.Fatal("form submission succeeded without its audit row")
	}
	drop()
	if countRows(t, st, `SELECT COUNT(*) FROM form_submissions`) != 0 ||
		countRows(t, st, `SELECT COUNT(*) FROM answers WHERE value='x'`) != 0 {
		t.Fatal("unaudited form version survived")
	}
	if _, err := st.SubmitFormAnswersAudited(f.recipientRowID, map[int64]string{f.questionID: "x"},
		FormSubmissionMeta{ActorID: f.recipientUser}, audit); err != nil {
		t.Fatal(err)
	}
	if rec, _ := st.GetRecipient(f.recipientRowID); rec.Status != model.RecipientAnswered {
		t.Fatalf("recipient not answered with the version: %+v", rec)
	}

	drop = failAudit(t, st, "recipient.status")
	states, _ := st.CaseRecipientStates(f.caseID)
	if err := st.SetRecipientStatusWithReasonAudited(f.recipientRowID, states[f.recipientRowID], model.RecipientReviewing, "", f.senderUser,
		AuditRecord{ActorID: f.senderUser, Action: "recipient.status", EntityType: "case", EntityID: f.caseID, Detail: "確認中"}); err == nil {
		t.Fatal("recipient status succeeded without its audit row")
	}
	drop()
	if rec, _ := st.GetRecipient(f.recipientRowID); rec.Status != model.RecipientAnswered {
		t.Fatalf("unaudited recipient status survived: %+v", rec)
	}

	// File submission by external reference, and a final submission.
	fileCase, err := st.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: "ファイル案件",
		SenderOrgID: f.senderOrg, OwnerOrgID: f.senderOrg, OwnerUserID: f.senderUser,
		Status: model.CaseSent, RecipientOrg: []int64{f.recipientOrg}})
	if err != nil {
		t.Fatal(err)
	}
	frecs, _ := st.ListRecipients(fileCase)
	link := []model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{
		Route: model.ReferenceApprovalSystem, DocumentNumber: "決裁-1", FileName: "a.xlsx"}}}
	drop = failAudit(t, st, "recipient.submission")
	if _, err := st.CreateSubmissionRecordGuardedAudited(frecs[0].ID, f.recipientUser, "", false,
		time.Time{}, "", nil, link, SubmissionGuard{}, func(model.Submission) AuditRecord {
			return AuditRecord{ActorID: f.recipientUser, Action: "recipient.submission", EntityType: "case", EntityID: fileCase, Detail: "提出"}
		}); err == nil {
		t.Fatal("submission succeeded without its audit row")
	}
	drop()
	if countRows(t, st, `SELECT COUNT(*) FROM submissions`) != 0 {
		t.Fatal("unaudited submission survived")
	}
	if rec, _ := st.GetRecipient(frecs[0].ID); rec.Status == model.RecipientAnswered {
		t.Fatal("recipient answered without a submission")
	}

	incoming, err := st.CreateCase(NewCase{Kind: model.CaseKindExternalIncoming, Title: "受照会",
		SenderOrgID: f.outsiderOrg, OwnerOrgID: f.senderOrg, OwnerUserID: f.senderUser,
		Status: model.CaseInProgress, RecipientOrg: []int64{f.senderOrg}})
	if err != nil {
		t.Fatal(err)
	}
	drop = failAudit(t, st, "case.final_submission")
	if _, err := st.CreateFinalSubmissionAudited(incoming, f.senderUser, time.Now(), model.FinalByMail, "文-1", "",
		nil, []model.FinalSubmissionLink{{ExternalFileReference: model.ExternalFileReference{
			Route: model.ReferenceEmail, DocumentNumber: "M1", FileName: "a.xlsx"}}},
		func(model.FinalSubmission) AuditRecord {
			return AuditRecord{ActorID: f.senderUser, Action: "case.final_submission", EntityType: "case", EntityID: incoming, Detail: "最終提出"}
		}); err == nil {
		t.Fatal("final submission succeeded without its audit row")
	}
	drop()
	if countRows(t, st, `SELECT COUNT(*) FROM final_submissions`) != 0 {
		t.Fatal("unaudited final submission survived")
	}
}

// v0.1.1-era database (through 0011, with data) to current,
// including 0026: a DB-only snapshot of the pre-migration state is
// left beside it, ordinary reopening makes no second copy, and a
// fresh database gets none.
func TestUpgradeFrom0011WithPreMigrationSnapshot(t *testing.T) {
	path := legacyDB(t, "0011_question_types.sql")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO questions(case_id,position,label,type) VALUES(1,1,'旧項目','text')`,
		`INSERT INTO comments(case_id,author_user_id,body) VALUES(1,1,'旧コメント')`,
		`INSERT INTO audit_log(actor_user_id,action,entity_type,entity_id,detail) VALUES(1,'case.create','case',1,'旧履歴')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	// check first: pending reported, nothing migrated, no snapshot.
	report, err := Check(path, CheckOptions{})
	if err != nil || len(report.Migrations.Pending) == 0 {
		t.Fatalf("pre-migration check %+v %v", report, err)
	}
	if snaps, _ := filepath.Glob(path + ".pre-migration-*.bak"); len(snaps) != 0 {
		t.Fatal("check made a snapshot")
	}

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	state, err := st.MigrationState()
	if err != nil || len(state.Pending) != 0 || state.LatestApplied() != "0028_initial_password_expiry.sql" {
		t.Fatalf("migration state %+v %v", state, err)
	}
	c, err := st.GetCase(1)
	if err != nil || c.Title != "internal" || c.HoldKind != "" || c.IsArchived() {
		t.Fatalf("case after migration %+v %v", c, err)
	}
	if countRows(t, st, `SELECT COUNT(*) FROM comments WHERE body='旧コメント'`) != 1 ||
		countRows(t, st, `SELECT COUNT(*) FROM questions WHERE label='旧項目'`) != 1 ||
		countRows(t, st, `SELECT COUNT(*) FROM audit_log WHERE detail='旧履歴'`) != 1 {
		t.Fatal("legacy data lost in migration")
	}
	st.Close()

	snaps, _ := filepath.Glob(path + ".pre-migration-*.bak")
	if len(snaps) != 1 {
		t.Fatalf("snapshots %v", snaps)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(snaps[0]); fi.Mode().Perm() != 0o600 {
			t.Fatalf("snapshot mode %o", fi.Mode().Perm())
		}
	}
	snap, err := openReadOnly(snaps[0])
	if err != nil {
		t.Fatal(err)
	}
	var latest, title string
	if err := snap.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&latest); err != nil {
		t.Fatal(err)
	}
	if err := snap.QueryRow(`SELECT title FROM cases WHERE id=1`).Scan(&title); err != nil {
		t.Fatal(err)
	}
	snap.Close()
	if latest != "0011_question_types.sql" || title != "internal" {
		t.Fatalf("snapshot is not the pre-migration state: %s %s", latest, title)
	}

	st, err = Open(path) // nothing pending: no second copy
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	if snaps, _ := filepath.Glob(path + ".pre-migration-*.bak"); len(snaps) != 1 {
		t.Fatalf("ordinary startup copied again: %v", snaps)
	}

	fresh := filepath.Join(t.TempDir(), "fresh.db")
	st, err = Open(fresh)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	if snaps, _ := filepath.Glob(fresh + ".pre-migration-*.bak"); len(snaps) != 0 {
		t.Fatal("fresh database got a pre-migration snapshot")
	}
}

// If the snapshot cannot be made, migrations are not applied.
func TestPreMigrationSnapshotFailureFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("read-only directory does not refuse writes here")
	}
	path := legacyDB(t, "0011_question_types.sql")
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if st, err := Open(path); err == nil {
		st.Close()
		t.Fatal("migrated without a snapshot")
	}
	_ = os.Chmod(dir, 0o700)
	db, err := openReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var latest string
	if err := db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&latest); err != nil {
		t.Fatal(err)
	}
	if latest != "0011_question_types.sql" {
		t.Fatalf("migrations ran anyway: %s", latest)
	}
}

// The snapshot helper itself refuses (the Open integration above is
// skipped where a read-only directory still allows writes).
func TestPreMigrationBackupError(t *testing.T) {
	st := newProductionTestStore(t) // snapshot subject: see testdb_test.go
	dest := filepath.Join(t.TempDir(), "missing", "x.db")
	if _, err := preMigrationBackup(st.db, dest, MigrationState{Pending: []string{"9999.sql"}}); err == nil {
		t.Fatal("snapshot into a missing directory succeeded")
	}
}
