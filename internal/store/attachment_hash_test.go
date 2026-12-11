package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shokai/internal/model"
)

// 0023 attachment SHA-256 and the shared disk-space thresholds:
// new rows record the hash of the bytes registered, old rows stay
// honestly unhashed, and check / backup keep recorded and computed
// apart.

// TestMain gives the store tests a roomy disk (see diskSpaceOf):
// the disk thresholds are tested by stating numbers, never by
// hoping the host's temporary directory is large enough.
func TestMain(m *testing.M) {
	diskSpaceOf = func(string) (int64, int64, bool) { return 100 << 30, 50 << 30, true }
	os.Exit(m.Run())
}

func shaOf(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

func TestAttachmentHashMigration0023(t *testing.T) {
	for _, through := range []string{"0011_question_types.sql", "0022_auditable_records.sql"} {
		path := legacyDB(t, through)
		// An old attachment whose bytes are right there on disk:
		// the migration could hash them, and must not.
		old := filepath.Join(filepath.Dir(path), "attachments", "1", "old-name")
		if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(old, []byte("old-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", "file:"+path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO attachments(id,case_id,file_name,size,storage_name,uploaded_by)
			VALUES(1,1,'旧様式.csv',9,'old-name',1)`); err != nil {
			t.Fatalf("%s: %v", through, err)
		}
		db.Close()

		// Check meets the database before any migration (0011 has no
		// sha256 column at all) and reports size-only, not an error.
		report, err := Check(path, CheckOptions{})
		if err != nil {
			t.Fatalf("%s pre-migration check: %v", through, err)
		}
		if report.FilesReferenced != 1 || report.SizeOnly != 1 || report.HashesVerified != 0 {
			t.Fatalf("%s pre-migration check %+v", through, report)
		}

		st, err := Open(path)
		if err != nil {
			t.Fatalf("%s: %v", through, err)
		}
		a, err := st.GetAttachment(1)
		if err != nil || a.SHA256 != "" || a.Size != 9 {
			t.Fatalf("%s old row was backfilled: %+v %v", through, a, err)
		}
		// A new row records what the caller computed, folded to
		// lower case.
		writeStored(t, st, 1, "new-name", "new-bytes")
		id, err := st.CreateAttachment(model.Attachment{CaseID: 1, FileName: "新様式.csv",
			Size: 9, StorageName: "new-name", SHA256: strings.ToUpper(shaOf("new-bytes")), UploadedBy: 1})
		if err != nil {
			t.Fatal(err)
		}
		if a, _ := st.GetAttachment(id); a.SHA256 != shaOf("new-bytes") {
			t.Fatalf("%s new row hash %+v", through, a)
		}
		if report, err := Check(path, CheckOptions{}); err != nil ||
			report.HashesVerified != 1 || report.SizeOnly != 1 {
			t.Fatalf("%s check %+v %v", through, report, err)
		}
		st.Close()
		st2, err := Open(path) // idempotent; the old row stays unhashed
		if err != nil {
			t.Fatal(err)
		}
		if a, _ := st2.GetAttachment(1); a.SHA256 != "" {
			t.Fatalf("%s reopen backfilled %+v", through, a)
		}
		st2.Close()
	}
}

func TestAttachmentHashCheckAndBackup(t *testing.T) {
	st := newProductionTestStore(t) // check/backup subject: see testdb_test.go
	f := newFixture(t, st, model.CaseSent)
	writeStored(t, st, f.caseID, "hashed", "template-v1")
	writeStored(t, st, f.caseID, "legacy", "old-template")
	if _, err := st.CreateAttachment(model.Attachment{CaseID: f.caseID, FileName: "様式.csv",
		Size: 11, StorageName: "hashed", SHA256: shaOf("template-v1"), UploadedBy: f.senderUser}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateAttachment(model.Attachment{CaseID: f.caseID, FileName: "旧添付.csv",
		Size: 12, StorageName: "legacy", UploadedBy: f.senderUser}); err != nil {
		t.Fatal(err)
	}
	if st2, err := st.SystemStatus(); err != nil || st2.FilesUnhashed != 1 || st2.FilesReferenced != 2 {
		t.Fatalf("system status %+v %v", st2, err)
	}

	result, err := Backup(st.path, filepath.Join(t.TempDir(), "backups"),
		BackupOptions{Now: time.Date(2026, 12, 11, 9, 0, 0, 0, time.Local)})
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]ManifestFile{}
	for _, mf := range result.Manifest.Files {
		byPath[mf.Path] = mf
	}
	hashed := byPath[fmt.Sprintf("attachments/%d/hashed", f.caseID)]
	if hashed.SHA256 != shaOf("template-v1") || hashed.RecordedSHA256 != hashed.SHA256 {
		t.Fatalf("hashed manifest entry %+v", hashed)
	}
	// Computed at backup time, recorded never: the two fields must
	// not collapse into one claim.
	legacy := byPath[fmt.Sprintf("attachments/%d/legacy", f.caseID)]
	if legacy.SHA256 != shaOf("old-template") || legacy.RecordedSHA256 != "" {
		t.Fatalf("legacy manifest entry %+v", legacy)
	}
	if db := byPath["shokai.db"]; db.SHA256 == "" || db.RecordedSHA256 != "" {
		t.Fatalf("database manifest entry %+v", db)
	}

	// Same size, different bytes: only the recorded hash catches it.
	writeStored(t, st, f.caseID, "hashed", "template-v2")
	report, err := Check(st.path, CheckOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if report.OK() || report.HashesVerified != 0 || report.SizeOnly != 1 ||
		!strings.Contains(strings.Join(report.Problems, "\n"), "SHA-256 が記録と違います") {
		t.Fatalf("tampered check %+v", report)
	}
	// And backup marks it instead of silently taking the new bytes
	// as the record.
	result, err = Backup(st.path, filepath.Join(t.TempDir(), "backups2"),
		BackupOptions{Now: time.Date(2026, 12, 11, 9, 1, 0, 0, time.Local)})
	if err == nil || result == nil ||
		!strings.Contains(strings.Join(result.Manifest.Problems, "\n"), "SHA-256 が記録と違います") {
		t.Fatalf("tampered backup %+v %v", result, err)
	}
	for _, mf := range result.Manifest.Files {
		if mf.Path == fmt.Sprintf("attachments/%d/hashed", f.caseID) &&
			(mf.SHA256 != shaOf("template-v2") || mf.RecordedSHA256 != shaOf("template-v1")) {
			t.Fatalf("tampered manifest entry %+v", mf)
		}
	}
}

func TestNextEditionTemplateHash(t *testing.T) {
	st := newTestStore(t)
	a := mkOrg(t, st, "取りまとめ", "a", "internal", 0)
	b := mkOrg(t, st, "担当課", "b", "internal", 0)
	ua := mkUser(t, st, a, "A", "a@x", "staff")
	mk := func(title, storage, body, sha string) int64 {
		id, err := st.CreateCase(NewCase{Kind: "internal", Title: title, SenderOrgID: a, OwnerOrgID: a,
			OwnerUserID: ua, Status: "sent", Deadline: "2026-12-20", ResponseMethod: model.ResponseFile,
			RecipientOrg: []int64{b}})
		if err != nil {
			t.Fatal(err)
		}
		writeStored(t, st, id, storage, body)
		if _, err := st.CreateAttachment(model.Attachment{CaseID: id, FileName: "様式.csv",
			Size: int64(len(body)), StorageName: storage, SHA256: sha, UploadedBy: ua,
			Kind: model.AttachmentTemplate, TemplateState: model.TemplateCurrent}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// A pre-0023 template: the carried row records the hash of the
	// bytes copied now; the source row stays unhashed.
	src := mk("旧様式の調査", "legacy-form", "legacy-form-bytes", "")
	next, err := st.CreateNextEdition(src, ua)
	if err != nil {
		t.Fatal(err)
	}
	atts, _ := st.ListAttachments(next)
	if len(atts) != 1 || atts[0].SHA256 != shaOf("legacy-form-bytes") {
		t.Fatalf("carried attachments %+v", atts)
	}
	if old, _ := st.ListAttachments(src); len(old) != 1 || old[0].SHA256 != "" {
		t.Fatalf("source row touched %+v", old)
	}
	// A hashed template whose bytes changed at the same size is not
	// carried under a fresh, matching hash, and no edition appears.
	bad := mk("壊れた様式の調査", "bad-form", "form-v1", shaOf("form-v1"))
	writeStored(t, st, bad, "bad-form", "form-v2")
	if _, err := st.CreateNextEdition(bad, ua); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("damaged template carried: %v", err)
	}
	if n, err := st.nextCaseID(bad); err != nil || n != 0 {
		t.Fatalf("edition created anyway: %d %v", n, err)
	}
}

func TestSeedAttachmentsAreHashed(t *testing.T) {
	for _, kind := range []string{DemoGovernment, DemoCompany} {
		st := newTestStore(t)
		if _, err := st.SeedDemo(kind); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		atts, err := st.ListAllAttachments()
		if err != nil || len(atts) == 0 {
			t.Fatalf("%s attachments %+v %v", kind, atts, err)
		}
		for _, a := range atts {
			if a.IsExternal() {
				if a.SHA256 == "" {
					t.Errorf("%s external seed attachment has no declared hash: %+v", kind, a)
				}
				continue
			}
			body, err := os.ReadFile(st.AttachmentFilePath(a.CaseID, a.StorageName))
			if err != nil || a.SHA256 == "" || a.SHA256 != shaOf(string(body)) {
				t.Errorf("%s seed attachment %+v: %v", kind, a, err)
			}
		}
	}
}

func TestDiskSpaceThresholds(t *testing.T) {
	const gib = 1 << 30
	for _, tc := range []struct {
		name        string
		total, free int64
		known       bool
		want        DiskSpaceLevel
	}{
		{"roomy", 100 * gib, 50 * gib, true, DiskSpaceOK},
		{"exactly 10%", 100 * gib, 10 * gib, true, DiskSpaceOK},
		{"just under 10%", 100 * gib, 10*gib - 1, true, DiskSpaceWarning},
		{"exactly 5% is warning, not critical", 100 * gib, 5 * gib, true, DiskSpaceWarning},
		{"just under 5%", 100 * gib, 5*gib - 1, true, DiskSpaceCritical},
		{"exactly 5 GiB on a small disk", 40 * gib, 5 * gib, true, DiskSpaceOK},
		{"just under 5 GiB, share comfortable", 40 * gib, 5*gib - 1, true, DiskSpaceWarning},
		{"exactly 1 GiB is warning, not critical", 10 * gib, 1 * gib, true, DiskSpaceWarning},
		{"just under 1 GiB", 10 * gib, gib - 1, true, DiskSpaceCritical},
		{"huge volume, share low, absolute vast", 4 << 40, 300 * gib, true, DiskSpaceWarning},
		{"empty disk", 100 * gib, 0, true, DiskSpaceCritical},
		{"total does not divide evenly, at the share", 101, 11, true, DiskSpaceCritical}, // < 1 GiB anyway
		{"unknown", 0, 0, false, DiskSpaceUnknown},
		{"zero total", 0, 0, true, DiskSpaceUnknown},
		{"negative available", 100 * gib, -1, true, DiskSpaceUnknown},
	} {
		c := Capacity{DiskTotal: tc.total, DiskAvailable: tc.free, DiskKnown: tc.known}
		if got := c.DiskSpaceLevel(); got != tc.want {
			t.Errorf("%s: level %s, want %s", tc.name, got, tc.want)
		}
		msg := c.DiskSpaceMessage()
		switch tc.want {
		case DiskSpaceWarning:
			if !strings.Contains(msg, "少なくなっています") || !strings.Contains(msg, "10%未満または5 GB未満") {
				t.Errorf("%s: message %q", tc.name, msg)
			}
		case DiskSpaceCritical:
			if !strings.Contains(msg, "危険な水準") || !strings.Contains(msg, "5%未満または1 GB未満") {
				t.Errorf("%s: message %q", tc.name, msg)
			}
		default:
			if msg != "" {
				t.Errorf("%s: message %q, want none", tc.name, msg)
			}
		}
	}
	// The uneven-total share itself, at a scale where the absolute
	// thresholds do not decide: 10% of 1001 GiB is 100.1 GiB.
	c := Capacity{DiskTotal: 1001 * gib, DiskAvailable: 100 * gib, DiskKnown: true}
	if c.DiskSpaceLevel() != DiskSpaceWarning {
		t.Errorf("100 of 1001 GiB: %s", c.DiskSpaceLevel())
	}
	c.DiskAvailable = 101 * gib
	if c.DiskSpaceLevel() != DiskSpaceOK {
		t.Errorf("101 of 1001 GiB: %s", c.DiskSpaceLevel())
	}

	// Check files the same judgement: warning stays a warning,
	// critical is a problem (and so a nonzero exit), unknown and
	// roomy say nothing.
	for _, tc := range []struct {
		free            int64
		known           bool
		warnings, probs int
	}{
		{50 * gib, true, 0, 0},
		{8 * gib, true, 1, 0},
		{2 * gib, true, 0, 1},
		{0, false, 0, 0},
	} {
		report := &CheckReport{Capacity: Capacity{DiskTotal: 100 * gib, DiskAvailable: tc.free, DiskKnown: tc.known}}
		addDiskSpaceFinding(report)
		if len(report.Warnings) != tc.warnings || len(report.Problems) != tc.probs {
			t.Errorf("free %d known %v: warnings %v problems %v", tc.free, tc.known, report.Warnings, report.Problems)
		}
		if tc.probs > 0 && report.OK() {
			t.Error("critical disk reported OK")
		}
	}
}

func TestCheckReportsDiskSpace(t *testing.T) {
	st := newProductionTestStore(t) // check subject: see testdb_test.go
	t.Cleanup(func() {
		diskSpaceOf = func(string) (int64, int64, bool) { return 100 << 30, 50 << 30, true }
	})
	const gib = 1 << 30
	for _, tc := range []struct {
		free     int64
		known    bool
		ok       bool
		contains string
	}{
		{50 * gib, true, true, ""},
		{8 * gib, true, true, "少なくなっています"}, // warning: exit code stays clean
		{2 * gib, true, false, "危険な水準です"},  // critical: a problem
		{0, false, true, ""},
	} {
		diskSpaceOf = func(string) (int64, int64, bool) { return 100 * gib, tc.free, tc.known }
		report, err := Check(st.path, CheckOptions{})
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(append(report.Warnings, report.Problems...), "\n")
		if report.OK() != tc.ok || (tc.contains != "" && !strings.Contains(joined, tc.contains)) ||
			(tc.contains == "" && strings.Contains(joined, "ディスク")) {
			t.Errorf("free %d known %v: ok=%v warnings=%v problems=%v", tc.free, tc.known, report.OK(), report.Warnings, report.Problems)
		}
	}
}
