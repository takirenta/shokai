package web

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
)

// Retention / archive over HTTP (0026): transitions and their
// authority, default exclusion with explicit search, the POST
// read-only gate, hold-reason privacy, and the annual package's
// manifest, hashes and own-unit scope.

func unzipAll(t *testing.T, body string) map[string][]byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader([]byte(body)), int64(len(body)))
	if err != nil {
		t.Fatalf("zip: %v", err)
	}
	out := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		out[f.Name] = b
	}
	return out
}

func TestRetentionArchiveWebAndPackage(t *testing.T) {
	f := newWebFixture(t)
	st := f.store
	admin, _ := st.GetUserByLoginID(f.adminEmail)         // org A
	responder, _ := st.GetUserByLoginID(f.responderEmail) // org B
	other, _ := st.GetUserByLoginID("staff@c.example.jp")
	hash, _ := auth.HashPassword(testPassword)
	if _, err := st.CreateUser(other.OrgID, "他部署管理者", "admin@c.example.jp", model.RoleAdmin, hash, false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateUser(admin.OrgID, "閲覧者", "viewer@a.example.jp", model.RoleViewer, hash, false); err != nil {
		t.Fatal(err)
	}

	declared := sha256.Sum256([]byte("external body"))
	declaredHex := hex.EncodeToString(declared[:])
	id, err := st.CreateCase(store.NewCase{Kind: model.CaseKindInternal, Title: "年次保管の環境照会",
		SenderOrgID: admin.OrgID, OwnerOrgID: admin.OrgID, OwnerUserID: admin.ID,
		Status: model.CaseSent, ResponseMethod: model.ResponseFile,
		RecipientOrg: []int64{responder.OrgID}})
	if err != nil {
		t.Fatal(err)
	}
	recs, _ := st.ListRecipients(id)
	if _, err := st.CreateSubmission(recs[0].ID, responder.ID, "", false, nil,
		[]model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{
			Route: model.ReferenceApprovalSystem, DocumentNumber: "DOC-2026-1",
			FileName: "回答.xlsx", Size: 13, SHA256: declaredHex}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddAssignmentComment(id, recs[0].ID, responder.ID, "質疑の本文XYZ"); err != nil {
		t.Fatal(err)
	}
	storedBody := []byte("stored template bytes")
	storedHash := sha256.Sum256(storedBody)
	path := st.AttachmentFilePath(id, "storage-template")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, storedBody, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateAttachment(model.Attachment{CaseID: id, FileName: "様式.xlsx",
		StorageName: "storage-template", Size: int64(len(storedBody)),
		SHA256: hex.EncodeToString(storedHash[:]), UploadedBy: admin.ID,
		Kind: model.AttachmentTemplate, TemplateState: model.TemplateCurrent}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateCaseStatus(id, model.CaseClosed); err != nil {
		t.Fatal(err)
	}

	a := f.login(t, f.adminEmail)
	_, page := get(t, a, fmt.Sprintf("%s/cases/%d", f.base, id))
	csrf := csrfFrom(t, page)
	post := func(client *http.Client, suffix string, form url.Values) (int, string) {
		form.Set("csrf_token", csrf)
		return postForm(t, client, fmt.Sprintf("%s/cases/%d/%s", f.base, id, suffix), form)
	}
	if status, _ := post(a, "retention-review", url.Values{"retention_review_date": {"2026-04-01"}}); status != 200 {
		t.Fatalf("set review date = %d", status)
	}
	if status, _ := post(a, "hold", url.Values{"hold_kind": {"legal"}, "hold_reason": {"秘密のホールド理由"}}); status != 200 {
		t.Fatalf("hold = %d", status)
	}
	if status, _ := post(a, "archive", url.Values{}); status != http.StatusConflict {
		t.Fatalf("held archive = %d, want 409", status)
	}
	if _, body := get(t, a, f.base+"/archive?year=2026"); strings.Contains(body, "年次保管の環境照会") {
		t.Error("held case listed as a candidate")
	}
	if status, _ := post(a, "hold/release", url.Values{}); status != 200 {
		t.Fatalf("release = %d", status)
	}
	if _, body := get(t, a, f.base+"/archive?year=2026"); !strings.Contains(body, "年次保管の環境照会") {
		t.Error("due case missing from candidates")
	}
	if status, _ := post(a, "archive", url.Values{}); status != 200 {
		t.Fatalf("archive = %d", status)
	}
	// A hold after archiving, with a reason only A may read.
	if status, _ := post(a, "hold", url.Values{"hold_kind": {"legal"}, "hold_reason": {"秘密のホールド理由"}}); status != 200 {
		t.Fatalf("hold archived = %d", status)
	}

	// Daily work out, explicit search in.
	if _, body := get(t, a, f.base+"/cases?q="+url.QueryEscape("年次保管")); strings.Contains(body, "年次保管の環境照会") {
		t.Error("archived case in the default list")
	}
	if _, body := get(t, a, f.base+"/cases?archived=only&q="+url.QueryEscape("年次保管")); !strings.Contains(body, "年次保管の環境照会") {
		t.Error("archived-only search missed it")
	}
	if _, body := get(t, a, f.base+"/board"); strings.Contains(body, "年次保管の環境照会") {
		t.Error("archived case on the board")
	}
	// The POST gate: content refused, duplicate allowed.
	if status, _ := post(a, "comments", url.Values{"body": {"x"}}); status != http.StatusConflict {
		t.Errorf("archived comment = %d, want 409", status)
	}
	if status, _ := post(a, "status", url.Values{"status": {"sent"}, "reason": {"x"}}); status != http.StatusConflict {
		t.Errorf("archived status = %d, want 409", status)
	}
	if status, _ := post(a, "next-edition", url.Values{}); status != http.StatusConflict {
		t.Errorf("archived next edition = %d, want 409", status)
	}
	if status, _ := post(a, "duplicate", url.Values{}); status != 200 {
		t.Errorf("archived duplicate = %d, want 200", status)
	}

	year := time.Now().In(jst).Year()
	pkgURL := fmt.Sprintf("%s/archive/package.zip?year=%d", f.base, year)
	status, body := get(t, a, pkgURL)
	if status != 200 {
		t.Fatalf("package = %d: %s", status, body)
	}
	files := unzipAll(t, body)
	c, _ := st.GetCase(id)
	dir := "cases/" + c.UID() + "/"
	for _, name := range []string{"README.txt", "archive.json", "cases.csv", "manifest.csv", dir + "case.json"} {
		if _, ok := files[name]; !ok {
			t.Errorf("package missing %s (has %v)", name, keysOf(files))
		}
	}
	if !strings.Contains(string(files["README.txt"]), "外部ファイルの実体はこのパッケージに含まれていません") {
		t.Error("readme does not state external bodies are absent")
	}
	caseJSON := string(files[dir+"case.json"])
	for _, want := range []string{`"version": 11`, `"archived": true`, `"retention_review_date": "2026-04-01"`,
		"秘密のホールド理由", "質疑の本文XYZ", "DOC-2026-1", declaredHex} {
		if !strings.Contains(caseJSON, want) {
			t.Errorf("case.json missing %s", want)
		}
	}
	// Manifest: every named file's computed hash matches its bytes,
	// the stored file carries its recorded hash, and the external
	// reference is a manifest line with no file in the ZIP.
	rows, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(files["manifest.csv"], []byte{0xEF, 0xBB, 0xBF}))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	sawExternal, sawRecorded := false, false
	for _, row := range rows[1:] {
		if row[0] != "" && row[0] != "manifest.csv" {
			b, ok := files[row[0]]
			if !ok {
				t.Errorf("manifest names missing file %s", row[0])
				continue
			}
			sum := sha256.Sum256(b)
			if hex.EncodeToString(sum[:]) != row[2] {
				t.Errorf("manifest hash for %s does not match its bytes", row[0])
			}
		}
		if strings.Contains(row[5], "回答.xlsx") || strings.Contains(row[1], "外部参照") {
			if row[0] == "" && strings.Contains(row[5], "実体はこのZIPにありません") {
				sawExternal = true
			}
		}
		if row[3] == hex.EncodeToString(storedHash[:]) {
			sawRecorded = true
		}
	}
	if !sawExternal {
		t.Errorf("no manifest-only external reference line: %v", rows)
	}
	if !sawRecorded {
		t.Error("stored file's recorded hash missing from manifest")
	}
	for name := range files {
		if strings.Contains(name, "回答.xlsx") {
			t.Errorf("external body in package: %s", name)
		}
	}

	// Recipient unit: reads the case, never the hold reason, cannot
	// transition it, and its own package/candidates hold none of it.
	b := f.login(t, f.responderEmail)
	_, detail := get(t, b, fmt.Sprintf("%s/cases/%d", f.base, id))
	if strings.Contains(detail, "秘密のホールド理由") {
		t.Error("hold reason shown to the recipient unit")
	}
	if _, exported := get(t, b, f.base+"/export/all.json"); strings.Contains(exported, "秘密のホールド理由") ||
		!strings.Contains(exported, `"version": 11`) || !strings.Contains(exported, `"archived": true`) {
		t.Error("recipient full export leaks the hold reason or loses the archived case")
	}
	bcsrf := csrfFrom(t, detail)
	if status, _ := postForm(t, b, fmt.Sprintf("%s/cases/%d/unarchive", f.base, id),
		url.Values{"csrf_token": {bcsrf}}); status != http.StatusNotFound {
		t.Errorf("recipient unarchive = %d, want 404", status)
	}
	if _, body := get(t, b, pkgURL); zipContains(t, body, "年次保管", "質疑の本文XYZ") {
		t.Error("recipient unit package contains the consolidating unit's case")
	}
	// Another unit's administrator and a viewer get nothing either.
	ca := f.login(t, "admin@c.example.jp")
	if status, _ := get(t, ca, fmt.Sprintf("%s/cases/%d", f.base, id)); status != http.StatusNotFound {
		t.Errorf("other admin detail = %d", status)
	}
	if _, body := get(t, ca, pkgURL); zipContains(t, body, "年次保管") {
		t.Error("other administrator package contains the case")
	}
	v := f.login(t, "viewer@a.example.jp")
	if status, _ := get(t, v, f.base+"/archive"); status != http.StatusForbidden {
		t.Errorf("viewer archive page = %d, want 403", status)
	}
	if status, _ := get(t, v, pkgURL); status != http.StatusForbidden {
		t.Errorf("viewer package = %d, want 403", status)
	}
}

func zipContains(t *testing.T, body string, wants ...string) bool {
	t.Helper()
	for name, b := range unzipAll(t, body) {
		for _, want := range wants {
			if strings.Contains(name, want) || strings.Contains(string(b), want) {
				return true
			}
		}
	}
	return false
}

func keysOf(m map[string][]byte) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	return out
}
