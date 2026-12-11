package web

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shokai/internal/model"
	"shokai/internal/store"
)

// 0023 and five-year scale, web side: every upload path records the
// attachment SHA-256, the case ZIP and JSON keep recorded and
// computed apart, the board renders a bounded slice per column, and
// the admin system screen states the disk warning.

func webSHAOf(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

func TestAttachmentUploadHashesZIPAndJSON(t *testing.T) {
	f := newExcFixture(t)
	// Case creation with a template in the same request.
	code, body := f.upload(t, "a", "/cases", url.Values{
		"kind": {"internal"}, "response_method": {"file"}, "title": {"ハッシュ調査"},
		"deadline": {"2027-01-20"}, "recipient_org_id": {fmt.Sprint(f.org["b"])},
	}, []excFile{{"template_files", "様式v1.csv", "form-v1"}})
	want(t, "create with template", code, 200, body)
	cases, _ := f.store.ListCases("", f.org["a"], f.user["a"])
	if len(cases) != 1 {
		t.Fatalf("cases %+v", cases)
	}
	id := cases[0].ID
	atts, _ := f.store.ListAttachments(id)
	if len(atts) != 1 || atts[0].SHA256 != webSHAOf("form-v1") {
		t.Fatalf("creation template %+v", atts)
	}
	v1 := atts[0]

	// A direct upload, then a template replacement.
	code, body = f.upload(t, "a", fmt.Sprintf("/cases/%d/attachments", id),
		url.Values{"kind": {"reference"}}, []excFile{{"file", "参考.csv", "reference-bytes"}})
	want(t, "direct upload", code, 200, body)
	code, body = f.upload(t, "a", fmt.Sprintf("/cases/%d/attachments", id),
		url.Values{"kind": {"template"}, "replaces_attachment_id": {fmt.Sprint(v1.ID)},
			"replacement_reason": {"列を追加"}}, []excFile{{"file", "様式v2.csv", "form-v2"}})
	want(t, "replacement", code, 200, body)
	byName := map[string]model.Attachment{}
	atts, _ = f.store.ListAttachments(id)
	for _, a := range atts {
		byName[a.FileName] = a
	}
	if byName["参考.csv"].SHA256 != webSHAOf("reference-bytes") ||
		byName["様式v2.csv"].SHA256 != webSHAOf("form-v2") ||
		byName["様式v1.csv"].SHA256 != webSHAOf("form-v1") {
		t.Fatalf("uploaded hashes %+v", atts)
	}

	// A pre-0023 row beside them: bytes on disk, no recorded hash.
	legacyPath := f.store.AttachmentFilePath(id, "legacy-name")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, []byte("legacy-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CreateAttachment(model.Attachment{CaseID: id, FileName: "旧添付.csv",
		Size: 12, StorageName: "legacy-name", UploadedBy: f.user["a"]}); err != nil {
		t.Fatal(err)
	}

	// JSON: the recorded hash, and "" stated for the old row.
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/package.json", f.base, id))
	for _, wantText := range []string{`"version": 10`,
		`"sha256": "` + webSHAOf("form-v2") + `"`, `"sha256": ""`} {
		if !strings.Contains(body, wantText) {
			t.Errorf("package JSON lacks %q", wantText)
		}
	}

	// ZIP manifest: computed and recorded are separate columns, and
	// the legacy row's recorded column is blank.
	code, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/package.zip", f.base, id))
	want(t, "case ZIP", code, 200, "")
	zr, err := zip.NewReader(bytes.NewReader([]byte(body)), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	var manifest string
	for _, zf := range zr.File {
		if zf.Name == "manifest.csv" {
			rc, _ := zf.Open()
			b, _ := io.ReadAll(rc)
			rc.Close()
			manifest = strings.TrimPrefix(string(b), "\xef\xbb\xbf")
		}
	}
	rows, err := csv.NewReader(strings.NewReader(manifest)).ReadAll()
	if err != nil || len(rows) == 0 {
		t.Fatalf("manifest %v\n%s", err, manifest)
	}
	if !strings.Contains(rows[0][2], "ZIP作成時に計算") || !strings.Contains(rows[0][3], "空欄は未記録") {
		t.Fatalf("manifest header %v", rows[0])
	}
	found := map[string][]string{}
	for _, r := range rows[1:] {
		for _, name := range []string{"様式v2.csv", "旧添付.csv"} {
			if strings.Contains(r[0], name) {
				found[name] = r
			}
		}
	}
	if r := found["様式v2.csv"]; r == nil || r[2] != webSHAOf("form-v2") || r[3] != webSHAOf("form-v2") {
		t.Fatalf("hashed manifest row %v", r)
	}
	if r := found["旧添付.csv"]; r == nil || r[2] != webSHAOf("legacy-bytes") || r[3] != "" {
		t.Fatalf("legacy manifest row %v", r)
	}

	// A hashed attachment changed at the same size fails the ZIP
	// whole, the way a submission file always has.
	v2 := byName["様式v2.csv"]
	if err := os.WriteFile(f.store.AttachmentFilePath(id, v2.StorageName), []byte("form-XX"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/package.zip", f.base, id))
	want(t, "tampered attachment ZIP", code, 500, body)
	if !strings.Contains(body, "記録されたSHA-256と一致しません") {
		t.Fatalf("tampered ZIP message %s", body)
	}
}

func TestBoardBoundedPerColumn(t *testing.T) {
	f := newExcFixture(t)
	mk := func(kind, title, status string, owner, recipient int64) {
		t.Helper()
		ownerUser := f.user["a"]
		if owner == f.org["c"] {
			ownerUser = f.user["c"]
		}
		nc := store.NewCase{Kind: kind, Title: title, SenderOrgID: owner, OwnerOrgID: owner,
			OwnerUserID: ownerUser, Status: status, ResponseMethod: model.ResponseFile,
			RecipientOrg: []int64{recipient}}
		if kind == model.CaseKindExternalIncoming {
			nc.SenderOrgID = f.org["x"]
		}
		if _, err := f.store.CreateCase(nc); err != nil {
			t.Fatal(err)
		}
	}
	// Two columns past the bound, so the slice is per column and not
	// a global budget; one invisible case, and another kind.
	for i := 1; i <= 55; i++ {
		mk(model.CaseKindInternal, fmt.Sprintf("閉じた案件-%02d-終", i), model.CaseClosed, f.org["a"], f.org["b"])
	}
	for i := 1; i <= 52; i++ {
		mk(model.CaseKindInternal, fmt.Sprintf("発出案件-%02d-終", i), model.CaseSent, f.org["a"], f.org["b"])
	}
	mk(model.CaseKindInternal, "見えない閉じた案件", model.CaseClosed, f.org["c"], f.org["d"])
	mk(model.CaseKindExternalIncoming, "省からの照会-終", model.CaseInProgress, f.org["a"], f.org["b"])

	code, body := get(t, f.cl["a"], f.base+"/board?kind=internal")
	want(t, "board", code, 200, "")
	// Newest 50 of each column, newest first, totals stated.
	for _, wantText := range []string{
		"(50 / 全55件)", "(50 / 全52件)",
		"閉じた案件-55-終", "閉じた案件-06-終", "発出案件-52-終", "発出案件-03-終",
		"新しい順に50件だけを表示しています",
		"/cases?kind=internal&amp;status=closed", "/cases?kind=internal&amp;status=sent",
		"この列の全55件を一覧で見る",
	} {
		if !strings.Contains(body, wantText) {
			t.Errorf("board lacks %q", wantText)
		}
	}
	for _, gone := range []string{"閉じた案件-05-終", "閉じた案件-01-終",
		"発出案件-02-終", "発出案件-01-終", "見えない閉じた案件", "省からの照会-終"} {
		if strings.Contains(body, gone) {
			t.Errorf("board renders %q", gone)
		}
	}
	if strings.Index(body, "閉じた案件-55-終") > strings.Index(body, "閉じた案件-06-終") {
		t.Error("closed column is not newest first")
	}
	// Exactly the rendered cards carry keyboard markers.
	if n := strings.Count(body, `<a data-kbd-item href="/cases/`); n != 100 {
		t.Errorf("keyboard markers %d, want 100", n)
	}
	// The overflow link lands on exactly that column, paged: the
	// cases the board left out are on the list's second page.
	_, body = get(t, f.cl["a"], f.base+"/cases?kind=internal&status=closed&page=2")
	if !strings.Contains(body, "閉じた案件-01-終") || strings.Contains(body, "発出案件-") {
		t.Fatal("overflow list is not the closed column")
	}
	// The kind tabs keep their own columns and counts.
	_, body = get(t, f.cl["a"], f.base+"/board?kind=external_incoming")
	if !strings.Contains(body, "省からの照会-終") || !strings.Contains(body, "(1 / 全1件)") ||
		strings.Contains(body, "閉じた案件-") || strings.Contains(body, "だけを表示しています") {
		t.Fatal("incoming board")
	}
	if n := strings.Count(body, `<a data-kbd-item href="/cases/`); n != 1 {
		t.Errorf("incoming keyboard markers %d", n)
	}
}

func TestAdminSystemDiskWarning(t *testing.T) {
	f := newExcFixture(t)
	srv, err := New(f.store)
	if err != nil {
		t.Fatal(err)
	}
	const gib = 1 << 30
	render := func(c store.Capacity) string {
		var buf bytes.Buffer
		data := adminSystemData{Status: store.SystemStatus{Capacity: c, FilesUnhashed: 3},
			DiskTotal: store.HumanBytes(c.DiskTotal), DiskAvailable: store.HumanBytes(c.DiskAvailable)}
		if err := srv.tmpl["admin_system.html"].ExecuteTemplate(&buf, "content", pageData{Data: data}); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	warning := render(store.Capacity{DiskTotal: 100 * gib, DiskAvailable: 8 * gib, DiskKnown: true})
	if !strings.Contains(warning, "ディスクの空き容量が少なくなっています") ||
		!strings.Contains(warning, "SHA-256未記録") || !strings.Contains(warning, "3 件") {
		t.Fatalf("warning screen:\n%s", warning)
	}
	critical := render(store.Capacity{DiskTotal: 100 * gib, DiskAvailable: 2 * gib, DiskKnown: true})
	if !strings.Contains(critical, "危険な水準です") || !strings.Contains(critical, "終了コード1") {
		t.Fatalf("critical screen:\n%s", critical)
	}
	for name, c := range map[string]store.Capacity{
		"roomy":   {DiskTotal: 100 * gib, DiskAvailable: 50 * gib, DiskKnown: true},
		"unknown": {},
	} {
		body := render(c)
		if strings.Contains(body, "少なくなっています") || strings.Contains(body, "危険な水準です") {
			t.Errorf("%s screen warns:\n%s", name, body)
		}
		// The thresholds themselves are always stated.
		if !strings.Contains(body, "10%未満または5 GB未満で警告") {
			t.Errorf("%s screen lacks thresholds", name)
		}
	}
	if body := render(store.Capacity{}); !strings.Contains(body, "この環境では取得できません") {
		t.Fatal("unknown disk not stated")
	}
}
