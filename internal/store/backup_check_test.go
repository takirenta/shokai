package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shokai/internal/model"
)

// opsFixture is a data directory with one of everything backup and
// check must handle: a live attachment, a logically deleted one
// (bytes kept), a submission file with a recorded hash, and rows
// whose bytes were purged (storage_name = ”).
type opsFixture struct {
	st            *Store
	f             fixture
	attachment    string // storage name
	deleted       string
	submission    string
	submissionSum string
}

func writeStored(t *testing.T, st *Store, caseID int64, name, body string) {
	t.Helper()
	path := st.AttachmentFilePath(caseID, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newOpsFixture(t *testing.T) opsFixture {
	t.Helper()
	// Backup and check are the subject here: production settings
	// throughout (testdb_test.go).
	st := newProductionTestStore(t)
	f := newFixture(t, st, model.CaseSent)
	o := opsFixture{st: st, f: f, attachment: "att-1", deleted: "att-deleted", submission: "sub-1"}
	if _, err := st.db.Exec(`UPDATE cases SET file_handoff='upload' WHERE id=?`, f.caseID); err != nil {
		t.Fatal(err)
	}
	writeStored(t, st, f.caseID, o.attachment, "template bytes")
	writeStored(t, st, f.caseID, o.deleted, "deleted but kept")
	subBody := "a,b\n1,2\n"
	writeStored(t, st, f.caseID, o.submission, subBody)
	sum := sha256.Sum256([]byte(subBody))
	o.submissionSum = hex.EncodeToString(sum[:])

	if _, err := st.CreateAttachment(model.Attachment{
		CaseID: f.caseID, FileName: "様式.xlsx", Size: int64(len("template bytes")),
		StorageName: o.attachment, UploadedBy: f.senderUser,
	}); err != nil {
		t.Fatal(err)
	}
	deletedID, err := st.CreateAttachment(model.Attachment{
		CaseID: f.caseID, FileName: "旧様式.xlsx", Size: int64(len("deleted but kept")),
		StorageName: o.deleted, UploadedBy: f.senderUser,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteAttachment(deletedID); err != nil {
		t.Fatal(err)
	}
	sub, err := st.CreateSubmission(f.recipientRowID, f.recipientUser, "", false,
		[]model.SubmissionFile{{FileName: "回答.csv", Size: int64(len(subBody)),
			StorageName: o.submission, SHA256: o.submissionSum}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Purged bytes: the rows stay as the record, storage_name = ''.
	if _, err := st.db.Exec(`INSERT INTO attachments (case_id, file_name, size, storage_name) VALUES (?, '破棄済み', 10, '')`, f.caseID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO submission_files (submission_id, file_name, size, storage_name, sha256) VALUES (?, '破棄済み.csv', 10, '', 'x')`, sub.ID); err != nil {
		t.Fatal(err)
	}
	return o
}

func (o opsFixture) path(name string) string {
	return o.st.AttachmentFilePath(o.f.caseID, name)
}

func TestCheckClean(t *testing.T) {
	o := newOpsFixture(t)
	report, err := Check(o.st.path, CheckOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !report.OK() {
		t.Fatalf("problems: %v", report.Problems)
	}
	if !report.IntegrityOK || report.FilesReferenced != 3 || report.FilesOK != 3 {
		t.Errorf("integrity=%v referenced=%d ok=%d", report.IntegrityOK, report.FilesReferenced, report.FilesOK)
	}
	// Only the submission file recorded a hash; attachments are
	// size-only and counted as such, not implied verified.
	if report.HashesVerified != 1 || report.SizeOnly != 2 || report.SkippedEmpty != 2 || report.Orphans != 0 {
		t.Errorf("hashes=%d sizeOnly=%d skipped=%d orphans=%d",
			report.HashesVerified, report.SizeOnly, report.SkippedEmpty, report.Orphans)
	}
	if report.Capacity.DBBytes == 0 || report.Capacity.AttachmentFiles != 3 || report.Capacity.AttachmentBytes == 0 {
		t.Errorf("capacity: %+v", report.Capacity)
	}
	if len(report.Migrations.Pending) != 0 || report.Migrations.LatestApplied() == "" {
		t.Errorf("migrations: %+v", report.Migrations)
	}
}

func TestBackupRestoreAndCheck(t *testing.T) {
	o := newOpsFixture(t)
	root := filepath.Join(t.TempDir(), "backups")
	// The store stays open: the snapshot must be consistent with a
	// live WAL, the way a cron backup meets a running server.
	result, err := Backup(o.st.path, root, BackupOptions{Now: time.Date(2026, 12, 11, 7, 30, 0, 0, time.Local)})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(result.Dir) != "2026-12-11-073000" {
		t.Errorf("snapshot dir = %s", result.Dir)
	}
	m := result.Manifest
	if m.FormatVersion != 1 || m.SourceDBName != filepath.Base(o.st.path) || len(m.Migrations) == 0 ||
		len(m.Files) != 4 || m.SkippedEmpty != 2 || len(m.Problems) != 0 || m.AppVersion == "" {
		t.Errorf("manifest: %+v", m)
	}
	for _, f := range m.Files {
		sum, size, err := hashFile(filepath.Join(result.Dir, filepath.FromSlash(f.Path)))
		if err != nil || sum != f.SHA256 || size != f.Size {
			t.Errorf("manifest entry %s: err=%v sum=%s size=%d", f.Path, err, sum, size)
		}
	}
	if _, err := os.Stat(filepath.Join(result.Dir, "shokai.db-wal")); !os.IsNotExist(err) {
		t.Errorf("snapshot carries a WAL: %v", err)
	}
	// Deleted-but-kept bytes are in the snapshot.
	if _, err := os.Stat(filepath.Join(result.Dir, "attachments", "1", o.deleted)); err != nil {
		// case id is not assumed; fall back to the manifest
		found := false
		for _, f := range m.Files {
			if strings.HasSuffix(f.Path, "/"+o.deleted) {
				found = true
			}
		}
		if !found {
			t.Error("deleted attachment missing from snapshot")
		}
	}

	// Restore = copy the snapshot out and open it.
	restored := filepath.Join(t.TempDir(), "data")
	if err := os.CopyFS(restored, os.DirFS(result.Dir)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(restored, "manifest.json")); err != nil {
		t.Fatal(err)
	}
	report, err := Check(filepath.Join(restored, "shokai.db"), CheckOptions{})
	if err != nil || !report.OK() {
		t.Fatalf("check restored: err=%v problems=%v", err, report.Problems)
	}
	st, err := Open(filepath.Join(restored, "shokai.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var title string
	if err := st.db.QueryRow(`SELECT title FROM cases`).Scan(&title); err != nil || title != "テスト照会" {
		t.Errorf("restored case: %q %v", title, err)
	}
	body, err := os.ReadFile(st.AttachmentFilePath(o.f.caseID, o.submission))
	if err != nil || string(body) != "a,b\n1,2\n" {
		t.Errorf("restored submission: %q %v", body, err)
	}
}

func TestBackupIncrementalAndNoOverwrite(t *testing.T) {
	o := newOpsFixture(t)
	root := filepath.Join(t.TempDir(), "backups")
	at := time.Date(2026, 12, 11, 7, 30, 0, 0, time.Local)
	first, err := Backup(o.st.path, root, BackupOptions{Now: at})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Backup(o.st.path, root, BackupOptions{Now: at}); err == nil {
		t.Fatal("same-second backup overwrote the snapshot")
	}
	second, err := Backup(o.st.path, root, BackupOptions{Now: at.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if second.Manifest.FilesHardlinked != 3 || second.Manifest.FilesCopied != 0 {
		t.Fatalf("unchanged files: hardlinked=%d copied=%d",
			second.Manifest.FilesHardlinked, second.Manifest.FilesCopied)
	}
	rel := filepath.Join("attachments", filepath.Base(filepath.Dir(o.path(o.submission))), o.submission)
	a, _ := os.Stat(filepath.Join(first.Dir, rel))
	b, _ := os.Stat(filepath.Join(second.Dir, rel))
	if a == nil || b == nil || !os.SameFile(a, b) {
		t.Error("hard-linked snapshot files are not the same file")
	}
	// A changed file is copied again (and flagged: its recorded
	// hash no longer matches), the rest still link.
	if err := os.WriteFile(o.path(o.submission), []byte("a,b\n9,9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	third, err := Backup(o.st.path, root, BackupOptions{Now: at.Add(2 * time.Hour)})
	if !errors.Is(err, ErrBackupProblems) {
		t.Fatalf("changed submission: err=%v", err)
	}
	if third.Manifest.FilesCopied != 1 || third.Manifest.FilesHardlinked != 2 {
		t.Errorf("third: copied=%d hardlinked=%d", third.Manifest.FilesCopied, third.Manifest.FilesHardlinked)
	}
	// The old snapshot still holds the original bytes.
	body, _ := os.ReadFile(filepath.Join(first.Dir, rel))
	if string(body) != "a,b\n1,2\n" {
		t.Errorf("first snapshot changed: %q", body)
	}
}

func TestBackupRefusesDestinationInsideDataDir(t *testing.T) {
	o := newOpsFixture(t)
	if _, err := Backup(o.st.path, filepath.Join(o.st.dir, "backups"), BackupOptions{}); err == nil {
		t.Fatal("backup inside the data directory was allowed")
	}
	if _, err := Backup(o.st.path, o.st.dir, BackupOptions{}); err == nil {
		t.Fatal("backup onto the data directory was allowed")
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(o.st.dir, link); err == nil {
		if _, err := Backup(o.st.path, filepath.Join(link, "backups"), BackupOptions{}); err == nil {
			t.Fatal("backup through a symlink into the data directory was allowed")
		}
	}
}

func TestCheckFindsDamage(t *testing.T) {
	o := newOpsFixture(t)
	// Same size, different bytes: only the hash catches it.
	os.WriteFile(o.path(o.submission), []byte("a,b\n9,9\n"), 0o644)
	os.WriteFile(o.path(o.attachment), []byte("short"), 0o644)
	os.Remove(o.path(o.deleted))
	writeStored(t, o.st, o.f.caseID, "orphan", "nobody points here")
	if _, err := o.st.db.Exec(`INSERT INTO attachments (case_id, file_name, size, storage_name) VALUES (?, 'evil', 1, '../evil')`, o.f.caseID); err != nil {
		t.Fatal(err)
	}
	report, err := Check(o.st.path, CheckOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if report.OK() {
		t.Fatal("damaged data directory passed")
	}
	joined := strings.Join(report.Problems, "\n")
	for _, want := range []string{"SHA-256 が記録と違います", "サイズが記録と違います", "ファイルがありません", "孤立ファイル", "安全でない storage_name"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing problem %q in:\n%s", want, joined)
		}
	}
	if report.Orphans != 1 {
		t.Errorf("orphans=%d", report.Orphans)
	}
	// Quick still finds everything but the hash.
	quick, err := Check(o.st.path, CheckOptions{Quick: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(quick.Problems, "\n"), "SHA-256") || quick.IntegrityRan {
		t.Errorf("quick ran the expensive passes: %v", quick.Problems)
	}
	if quick.OK() {
		t.Error("quick passed a damaged directory")
	}
}

func TestBackupKeepsAndMarksDamagedSnapshot(t *testing.T) {
	o := newOpsFixture(t)
	os.Remove(o.path(o.submission))
	writeStored(t, o.st, o.f.caseID, "orphan", "not copied")
	result, err := Backup(o.st.path, filepath.Join(t.TempDir(), "b"), BackupOptions{})
	if !errors.Is(err, ErrBackupProblems) || result == nil {
		t.Fatalf("result=%v err=%v", result, err)
	}
	if len(result.Manifest.Problems) != 1 || !strings.Contains(result.Manifest.Problems[0], "ファイルがありません") {
		t.Errorf("problems: %v", result.Manifest.Problems)
	}
	if result.Manifest.OrphansExcluded != 1 {
		t.Errorf("orphans excluded=%d", result.Manifest.OrphansExcluded)
	}
	for _, f := range result.Manifest.Files {
		if strings.HasSuffix(f.Path, "/orphan") || strings.HasSuffix(f.Path, "/"+o.submission) {
			t.Errorf("snapshot claims %s", f.Path)
		}
	}
	if _, err := os.Stat(filepath.Join(result.Dir, "shokai.db")); err != nil {
		t.Error("marked snapshot was not kept")
	}
}

func TestCheckCorruptionAndForeignKeys(t *testing.T) {
	o := newOpsFixture(t)
	// A dangling reference, planted with foreign keys off.
	if _, err := o.st.db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	if _, err := o.st.db.Exec(`INSERT INTO attachments (case_id, file_name, size, storage_name) VALUES (99999, 'x', 0, '')`); err != nil {
		t.Fatal(err)
	}
	o.st.db.Exec(`PRAGMA foreign_keys = ON`)
	report, err := Check(o.st.path, CheckOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(report.Problems, "\n"), "外部キー違反") {
		t.Errorf("foreign key violation not reported: %v", report.Problems)
	}

	// A file that is not a database at all must fail, not pass or be
	// created over.
	bogus := filepath.Join(t.TempDir(), "bogus.db")
	os.WriteFile(bogus, []byte(strings.Repeat("not sqlite ", 200)), 0o644)
	if report, err := Check(bogus, CheckOptions{}); err == nil && report.OK() {
		t.Error("corrupt file passed check")
	}
	missing := filepath.Join(t.TempDir(), "nope.db")
	if _, err := Check(missing, CheckOptions{}); err == nil {
		t.Error("missing database passed check")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Error("check created the database it was asked about")
	}
}

func TestNewerAndUnknownDatabaseRefused(t *testing.T) {
	for _, version := range []string{"9999_future.sql", "0001_forked.sql"} {
		o := newOpsFixture(t)
		if _, err := o.st.db.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, '2026-12-11T00:00:00Z')`, version); err != nil {
			t.Fatal(err)
		}
		o.st.Close()
		if _, err := Open(o.st.path); err == nil || !strings.Contains(err.Error(), version) {
			t.Errorf("%s: Open err=%v", version, err)
		}
		if _, err := Backup(o.st.path, filepath.Join(t.TempDir(), "b"), BackupOptions{}); err == nil {
			t.Errorf("%s: backup of an unknown schema was allowed", version)
		}
		report, err := Check(o.st.path, CheckOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if report.OK() || len(report.Migrations.Unknown) != 1 {
			t.Errorf("%s: check report %+v", version, report.Migrations)
		}
		if version == "9999_future.sql" && len(report.Migrations.Newer) != 1 {
			t.Errorf("newer not classified: %+v", report.Migrations)
		}
		if version == "0001_forked.sql" && len(report.Migrations.Newer) != 0 {
			t.Errorf("same-number unknown called newer: %+v", report.Migrations)
		}
	}
}

func TestCheckDoesNotMigrate(t *testing.T) {
	o := newOpsFixture(t)
	var latest string
	if err := o.st.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&latest); err != nil {
		t.Fatal(err)
	}
	if _, err := o.st.db.Exec(`DELETE FROM schema_migrations WHERE version = ?`, latest); err != nil {
		t.Fatal(err)
	}
	o.st.Close()
	report, err := Check(o.st.path, CheckOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Migrations.Pending) != 1 || report.Migrations.Pending[0] != latest {
		t.Fatalf("pending: %v", report.Migrations.Pending)
	}
	if len(report.Warnings) == 0 {
		t.Error("pending migration not warned about")
	}
	db, err := openReadOnly(o.st.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, latest).Scan(&n)
	if n != 0 {
		t.Error("check migrated the database")
	}
}
