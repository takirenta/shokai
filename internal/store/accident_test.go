package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shokai/internal/model"
)

// Accident exit at the store: masking is central, same bytes hide
// together, purge is hidden-only and shared-storage safe, and an
// orphaned case moves without breaking its party shape.

type accWorld struct {
	org  map[string]int64
	user map[string]int64
}

func newAccWorld(t *testing.T, st *Store) *accWorld {
	t.Helper()
	w := &accWorld{org: map[string]int64{}, user: map[string]int64{}}
	for _, o := range []struct{ k, name, kind string }{
		{"a", "企画係", "internal"}, {"b", "廃棄物課", "internal"}, {"c", "人事課", "internal"},
		{"d", "情報管理課", "internal"}, {"e", "空き課", "internal"}, {"f", "空き課2", "internal"},
		{"x", "外部省", "external"},
	} {
		id, err := st.CreateOrganizationFull(model.Organization{Name: o.name, Code: o.k, Kind: o.kind, Active: true})
		if err != nil {
			t.Fatal(err)
		}
		w.org[o.k] = id
	}
	for k, role := range map[string]string{"a": model.RoleStaff, "b": model.RoleStaff, "c": model.RoleStaff, "d": model.RoleAdmin} {
		id, err := st.CreateUser(w.org[k], "担当"+k, k+"@x.jp", role, "x", false)
		if err != nil {
			t.Fatal(err)
		}
		w.user[k] = id
	}
	return w
}

func (w *accWorld) caseTo(t *testing.T, st *Store, owner string, recs ...string) (int64, map[string]model.Recipient) {
	t.Helper()
	var ids []int64
	for _, r := range recs {
		ids = append(ids, w.org[r])
	}
	id, err := st.CreateCase(NewCase{Kind: model.CaseKindInternal, Title: "秘密の件名XYZ",
		SenderOrgID: w.org[owner], OwnerOrgID: w.org[owner], Status: model.CaseSent,
		ResponseMethod: model.ResponseFile, FileHandoff: model.FileHandoffUpload, RecipientOrg: ids})
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := st.ListRecipients(id)
	out := map[string]model.Recipient{}
	for k, oid := range w.org {
		for _, r := range rows {
			if r.OrgID == oid {
				out[k] = r
			}
		}
	}
	return id, out
}

func writeBytes(t *testing.T, st *Store, caseID int64, storage, body string) string {
	t.Helper()
	p := st.AttachmentFilePath(caseID, storage)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAccidentHideMaskCarriedAndPurge(t *testing.T) {
	st := newProductionTestStore(t) // purge subject: see testdb_test.go
	w := newAccWorld(t, st)
	caseID, recs := w.caseTo(t, st, "a", "b", "c")
	secretPath := writeBytes(t, st, caseID, "storage-secret", "SECRET-BYTES")
	samePath := writeBytes(t, st, caseID, "storage-same", "SECRET-BYTES")
	safePath := writeBytes(t, st, caseID, "storage-safe", "safe")
	secret := model.SubmissionFile{FileName: "住所録SECRET.csv", ContentType: "text/csv", Size: 12, StorageName: "storage-secret", SHA256: "hash-secret"}
	safe := model.SubmissionFile{FileName: "通常.csv", Size: 4, StorageName: "storage-safe", SHA256: "hash-safe"}
	v1, err := st.CreateSubmission(recs["b"].ID, w.user["b"], "", false, []model.SubmissionFile{secret, safe}, nil)
	if err != nil {
		t.Fatal(err)
	}
	carried := secret
	carried.Carried = true
	if _, err := st.CreateSubmission(recs["b"].ID, w.user["b"], "", false, []model.SubmissionFile{carried}, nil); err != nil {
		t.Fatal(err)
	}
	// Identical bytes re-uploaded by another recipient: same hash,
	// different storage. Hiding the report must take it too.
	again := secret
	again.StorageName = "storage-same"
	if _, err := st.CreateSubmission(recs["c"].ID, w.user["c"], "", false, []model.SubmissionFile{again}, nil); err != nil {
		t.Fatal(err)
	}
	fileID := v1.Files[0].ID

	if _, err := st.LookupAccidentItem(AccidentSubmissionFile, fileID, caseID+999); err == nil {
		t.Fatal("wrong case ID must not resolve")
	}
	it, err := st.LookupAccidentItem(AccidentSubmissionFile, fileID, caseID)
	if err != nil || it.AffectedRows != 3 || it.Version != 1 {
		t.Fatalf("lookup: %+v %v", it, err)
	}
	if _, err := st.HideAccidentItem(w.user["d"], AccidentSubmissionFile, fileID, caseID, "住所が書いてあった"); !errors.Is(err, ErrInvalidHideCategory) {
		t.Fatalf("free-text reason accepted: %v", err)
	}
	n, err := st.HideAccidentItem(w.user["d"], AccidentSubmissionFile, fileID, caseID, model.HidePersonalData)
	if err != nil || n != 3 {
		t.Fatalf("hide n=%d err=%v", n, err)
	}
	if _, err := st.HideAccidentItem(w.user["d"], AccidentSubmissionFile, fileID, caseID, model.HidePersonalData); !errors.Is(err, ErrAlreadyHidden) {
		t.Fatalf("second hide: %v", err)
	}
	// Every store read is masked; the safe file is untouched.
	subs, _ := st.ListSubmissionsForCase(caseID)
	hidden, live := 0, 0
	for _, s := range subs {
		for _, f := range s.Files {
			if f.IsHidden() {
				hidden++
				if f.FileName != "" || f.StorageName != "" || f.SHA256 != "" || f.Size != 0 ||
					f.HiddenReasonCategory != model.HidePersonalData || f.HiddenByName == "" {
					t.Fatalf("hidden row leaks: %+v", f)
				}
			} else {
				live++
			}
		}
	}
	if hidden != 3 || live != 1 {
		t.Fatalf("hidden=%d live=%d", hidden, live)
	}
	if f, _ := st.GetSubmissionFile(fileID); !f.IsHidden() || f.StorageName != "" {
		t.Fatalf("GetSubmissionFile leaks: %+v", f)
	}
	// A hidden file cannot be carried back in.
	masked, _ := st.GetSubmissionFile(fileID)
	if _, err := st.CreateSubmission(recs["b"].ID, w.user["b"], "", false, []model.SubmissionFile{masked}, nil); err == nil {
		t.Fatal("hidden file carried into a new version")
	}
	// Audit names the category, never the content, and is not case
	// history (watchers/other recipients must not learn of it).
	logs, _ := st.ListAudit(20)
	found := false
	for _, e := range logs {
		if strings.Contains(e.Detail, "SECRET") || strings.Contains(e.Detail, "hash-secret") || strings.Contains(e.Detail, "storage-secret") {
			t.Fatalf("audit leaks: %s", e.Detail)
		}
		if e.Action == "accident.hide" {
			found = true
			if e.EntityType == "case" || !strings.Contains(e.Detail, "個人情報の誤掲載") {
				t.Fatalf("audit entry: %+v", e)
			}
		}
	}
	if !found {
		t.Fatal("no hide audit entry")
	}

	// Comments: case-level, thread, and the 差し戻し copies.
	cid, _ := st.AddComment(caseID, w.user["b"], "SECRET-COMMENT")
	reason := "SECRET-REASON"
	tid, _ := st.AddAssignmentComment(caseID, recs["b"].ID, w.user["a"], "差し戻し理由："+reason)
	_ = st.SetRecipientStatusWithReason(recs["b"].ID, model.RecipientReturned, reason, w.user["a"])
	_ = st.Audit(w.user["a"], "recipient.status", "case", caseID, "差し戻し（理由："+reason+"）")
	_ = st.NotifyUsers([]int64{w.user["b"]}, caseID, model.NotifyAnswerReturned, "差し戻されました（理由："+reason+"）")
	for _, id := range []int64{cid, tid} {
		if _, err := st.HideAccidentItem(w.user["d"], AccidentComment, id, caseID, model.HideConfidential); err != nil {
			t.Fatal(err)
		}
	}
	comments, _ := st.ListComments(caseID)
	if len(comments) != 1 || comments[0].Body != "" || !comments[0].IsHidden() {
		t.Fatalf("case comment: %+v", comments)
	}
	thread, _ := st.ListThreadCommentsFor(caseID, w.org["a"])
	if len(thread) != 1 || thread[0].Body != "" {
		t.Fatalf("thread: %+v", thread)
	}
	all, _ := st.ListAllCaseComments()
	for _, c := range all {
		if strings.Contains(c.Body, "SECRET") {
			t.Fatalf("export comment leaks: %+v", c)
		}
	}
	rec, _ := st.GetRecipient(recs["b"].ID)
	notes, _ := st.ListNotifications(w.user["b"], 10)
	caseLogs, _ := st.ListAuditForCase(caseID)
	blob := rec.StatusReason
	for _, n := range notes {
		blob += n.Body
	}
	for _, e := range caseLogs {
		blob += e.Detail
	}
	if strings.Contains(blob, reason) || !strings.Contains(blob, "事故対応で非表示") {
		t.Fatalf("return-reason copies not scrubbed: %s", blob)
	}

	// Shared storage with an attachment: purge skips it whole.
	case2, recs2 := w.caseTo(t, st, "a", "b")
	sharedPath := writeBytes(t, st, case2, "storage-shared", "shared")
	sv, _ := st.CreateSubmission(recs2["b"].ID, w.user["b"], "", false,
		[]model.SubmissionFile{{FileName: "s.csv", StorageName: "storage-shared", SHA256: "h2"}}, nil)
	if _, err := st.CreateAttachment(model.Attachment{CaseID: case2, FileName: "s.csv", StorageName: "storage-shared", UploadedBy: w.user["a"]}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.HideAccidentItem(w.user["d"], AccidentSubmissionFile, sv.Files[0].ID, case2, model.HideOtherSensitive); err != nil {
		t.Fatal(err)
	}

	if f, c, _ := st.HiddenItemCounts(); f != 4 || c != 2 {
		t.Fatalf("counts f=%d c=%d", f, c)
	}
	rep, err := st.PurgeHiddenItems()
	if err != nil {
		t.Fatal(err)
	}
	if rep.FileRowsPurged != 3 || rep.PhysicalFilesRemoved != 2 || rep.CommentsPurged != 2 || rep.SkippedShared != 1 {
		t.Fatalf("purge: %+v", rep)
	}
	for _, p := range []string{secretPath, samePath} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("bytes remain: %s", p)
		}
	}
	for _, p := range []string{safePath, sharedPath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("live/shared bytes removed: %s", p)
		}
	}
	// The backup/check contract: purged rows reference nothing.
	var storage, body string
	_ = st.db.QueryRow(`SELECT storage_name FROM submission_files WHERE id = ?`, fileID).Scan(&storage)
	_ = st.db.QueryRow(`SELECT body FROM comments WHERE id = ?`, cid).Scan(&body)
	if storage != "" || body != "" {
		t.Fatalf("purged row still references content: %q %q", storage, body)
	}
	if f, _ := st.GetSubmissionFile(fileID); f.PurgedAt.IsZero() || f.HiddenReasonCategory == "" {
		t.Fatalf("tombstone lost: %+v", f)
	}
	if rep2, _ := st.PurgeHiddenItems(); rep2.FileRowsPurged != 0 || rep2.CommentsPurged != 0 {
		t.Fatalf("second purge: %+v", rep2)
	}
}

func TestOrphanedCaseReassignmentAndAttachmentRestore(t *testing.T) {
	st := newTestStore(t)
	w := newAccWorld(t, st)
	// A viewer alone does not staff a unit.
	if _, err := st.CreateUser(w.org["e"], "閲覧のみ", "v@x.jp", model.RoleViewer, "x", false); err != nil {
		t.Fatal(err)
	}
	orphan, _ := w.caseTo(t, st, "e", "b")
	normal, _ := w.caseTo(t, st, "a", "b")
	incoming, err := st.CreateCase(NewCase{Kind: model.CaseKindExternalIncoming, Title: "受照会秘密",
		SenderOrgID: w.org["x"], OwnerOrgID: w.org["f"], Status: model.CaseInProgress,
		ResponseMethod: model.ResponseFile, RecipientOrg: []int64{w.org["a"]}})
	if err != nil {
		t.Fatal(err)
	}
	list, _ := st.ListOrphanedCases()
	if len(list) != 2 {
		t.Fatalf("orphaned: %+v", list)
	}
	for _, o := range list {
		if o.UID == "" || o.OwnerOrgName == "" {
			t.Fatalf("orphan row: %+v", o)
		}
	}
	if err := st.ReassignOrphanedCase(w.user["d"], normal, w.user["c"]); !errors.Is(err, ErrCaseNotOrphaned) {
		t.Fatalf("staffed case moved: %v", err)
	}
	if err := st.ReassignOrphanedCase(w.user["d"], orphan, w.user["b"]); !errors.Is(err, ErrReassignTargetRecipient) {
		t.Fatalf("recipient target: %v", err)
	}
	if err := st.ReassignOrphanedCase(w.user["d"], orphan, 99999); !errors.Is(err, ErrInvalidReassignTarget) {
		t.Fatalf("bad target: %v", err)
	}
	if err := st.ReassignOrphanedCase(w.user["d"], orphan, w.user["a"]); err != nil {
		t.Fatal(err)
	}
	c, _ := st.GetCase(orphan)
	if c.OwnerOrgID != w.org["a"] || c.SenderOrgID != w.org["a"] || c.OwnerUserID != w.user["a"] {
		t.Fatalf("internal shape: %+v", c)
	}
	if err := st.ValidateCaseParties(c.Kind, c.SenderOrgID, c.OwnerOrgID, []int64{w.org["b"]}, nil); err != nil {
		t.Fatalf("parties broken: %v", err)
	}
	logs, _ := st.ListAuditForCase(orphan)
	if len(logs) == 0 || !strings.Contains(logs[len(logs)-1].Detail, "空き課") {
		t.Fatalf("history: %+v", logs)
	}
	// Incoming: external sender never changes; a recipient unit may
	// take over consolidation.
	if err := st.ReassignOrphanedCase(w.user["d"], incoming, w.user["a"]); err != nil {
		t.Fatal(err)
	}
	c, _ = st.GetCase(incoming)
	if c.SenderOrgID != w.org["x"] || c.OwnerOrgID != w.org["a"] {
		t.Fatalf("incoming shape: %+v", c)
	}
	if list, _ := st.ListOrphanedCases(); len(list) != 0 {
		t.Fatalf("still orphaned: %+v", list)
	}

	attID, err := st.CreateAttachment(model.Attachment{CaseID: normal, FileName: "様式.xlsx", StorageName: "att-1", UploadedBy: w.user["a"]})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteAttachment(attID); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.RestoreAttachment(attID); !ok {
		t.Fatal("restore failed")
	}
	if ok, _ := st.RestoreAttachment(attID); ok {
		t.Fatal("live attachment restored again")
	}
	if atts, _ := st.ListAttachments(normal); len(atts) != 1 {
		t.Fatalf("attachments: %+v", atts)
	}
}

// 0018 from a v0.1.1-era database and from current master before
// this round (0017, when present, rides along in filename order).
func TestAccidentMigrationFromV011AndCurrent(t *testing.T) {
	for _, through := range []string{"0011_question_types.sql", "0016_exceptions_and_submission_sets.sql"} {
		path := legacyDB(t, through)
		db, _ := sql.Open("sqlite", "file:"+path)
		if _, err := db.Exec(`INSERT INTO comments(case_id,author_user_id,body,case_recipient_id) VALUES(1,1,'旧質疑',1)`); err != nil {
			t.Fatal(err)
		}
		if through > "0011_question_types.sql" {
			for _, q := range []string{
				`INSERT INTO submissions(id,case_recipient_id,version,submitted_by) VALUES(1,1,1,1)`,
				`INSERT INTO submission_files(id,submission_id,file_name,storage_name,sha256) VALUES(1,1,'old.csv','abc','hash')`,
			} {
				if _, err := db.Exec(q); err != nil {
					t.Fatalf("%s: %v", through, err)
				}
			}
		}
		db.Close()
		st, err := Open(path)
		if err != nil {
			t.Fatalf("%s: %v", through, err)
		}
		var n int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = '0018_accident_hiding.sql'`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s: 0018 recorded %d (%v)", through, n, err)
		}
		thread, err := st.ListAssignmentComments(1, 1)
		if err != nil || len(thread) != 1 || thread[0].Body != "旧質疑" || thread[0].IsHidden() {
			t.Fatalf("%s: old comment %+v %v", through, thread, err)
		}
		if _, err := st.HideAccidentItem(1, AccidentComment, thread[0].ID, 1, model.HidePersonalData); err != nil {
			t.Fatalf("%s: hide old row: %v", through, err)
		}
		if through > "0011_question_types.sql" {
			if f, err := st.GetSubmissionFile(1); err != nil || f.FileName != "old.csv" {
				t.Fatalf("%s: old file %+v %v", through, f, err)
			}
		}
		st.Close()
	}
}
