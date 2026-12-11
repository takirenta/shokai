package web

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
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

func zipParts(t *testing.T, body string) (names, joined string) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader([]byte(body)), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		names += f.Name + "\n"
		rc, _ := f.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		joined += f.Name + "\n" + string(b) + "\n"
	}
	return
}

func TestExternalReferenceWebLedger(t *testing.T) {
	f := newExcFixture(t)
	accAdmin(t, f)
	sum := sha256.Sum256([]byte("external bytes"))
	hash := hex.EncodeToString(sum[:])

	code, body := f.post(t, "a", "/cases", url.Values{
		"kind": {"internal"}, "response_method": {"file"}, "title": {"参照台帳"}, "deadline": {"2026-12-31"},
		"recipient_org_id": {itoa(f.org["b"]), itoa(f.org["c"])},
		"attachment_kind":  {"template"}, "ref_route": {"shared_folder"},
		"ref_location": {`\\server\share\template.xlsx`}, "ref_file_name": {"template.xlsx"},
		"ref_size": {"10"}, "ref_sha256": {strings.Repeat("0", 64)},
	})
	want(t, "create reference case", code, 200, body)
	cases, _ := f.store.ListCases("", f.org["a"], f.user["a"])
	id := cases[0].ID
	if cases[0].FileHandoff != model.FileHandoffReference {
		t.Fatalf("policy %s", cases[0].FileHandoff)
	}
	atts, _ := f.store.ListAttachments(id)
	if len(atts) != 1 || !atts[0].IsExternal() {
		t.Fatalf("template refs %+v", atts)
	}
	if code, _ := get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/attachments/%d/download", f.base, id, atts[0].ID)); code != 404 {
		t.Fatalf("external template download %d", code)
	}
	_, _ = f.store.AddWatcher(id, f.user["w"], f.user["a"])
	rec := f.recs(t, id)
	path := answerPath(id, rec["b"].ID)

	code, body = f.upload(t, "b", path, nil, []excFile{{"files", "bytes.csv", "SECRET-BYTES"}})
	want(t, "bytes in reference case", code, 400, body)
	if _, err := os.Stat(filepath.Dir(f.store.AttachmentFilePath(id, "x"))); !os.IsNotExist(err) {
		t.Fatalf("reference case created a byte directory: %v", err)
	}
	refFields := url.Values{"ref_route": {"approval_system"}, "ref_document_number": {"SECRET-DOC"},
		"ref_file_name": {"SECRETREF.xlsx"}, "ref_size": {"14"}, "ref_sha256": {strings.ToUpper(hash)},
		"ref_note": {"決裁済み"}}
	code, body = f.post(t, "b", path, refFields)
	want(t, "record reference", code, 200, body)
	for _, s := range []string{"提出外部参照ID", "申告ハッシュあり（サーバ未検証）", "実体はShokaiにありません"} {
		if !strings.Contains(body, s) {
			t.Errorf("receipt missing %s", s)
		}
	}
	// Return and resubmit the complete set, carrying the exact ref.
	f.post(t, "a", statusPath(id, rec["b"].ID), url.Values{"status": {"reviewing"}})
	f.post(t, "a", statusPath(id, rec["b"].ID), url.Values{"status": {"returned"}, "reason": {"確認"}})
	subs, _ := f.store.ListSubmissionsForRecipient(rec["b"].ID)
	code, body = f.post(t, "b", path, url.Values{"submission_set": {"1"},
		"keep_link_id": {itoa(subs[0].Links[0].ID)}})
	want(t, "resubmit carried", code, 200, body)
	subs, _ = f.store.ListSubmissionsForRecipient(rec["b"].ID)
	if len(subs) != 2 || !subs[1].Links[0].Carried || subs[1].Links[0].DocumentNumber != "SECRET-DOC" {
		t.Fatalf("carried %+v", subs)
	}
	// Proxy email reference, then exception: collection manifest
	// states the exception and does not collect its reference.
	code, body = f.post(t, "a", answerPath(id, rec["c"].ID)+"?proxy=1", url.Values{
		"received_at": {"2026-12-10T09:30"}, "received_method": {"mail"},
		"ref_route": {"email"}, "ref_document_number": {"MAIL-C"}, "ref_file_name": {"c.xlsx"}})
	want(t, "proxy reference", code, 200, body)
	f.post(t, "a", statusPath(id, rec["c"].ID), url.Values{"status": {"excluded"}, "reason": {"対象外"}})

	for _, who := range []string{"c", "w"} {
		_, page := get(t, f.cl[who], fmt.Sprintf("%s/cases/%d", f.base, id))
		if strings.Contains(page, "SECRETREF") || strings.Contains(page, "SECRET-DOC") || strings.Contains(page, hash) {
			t.Fatalf("%s sees submitted reference", who)
		}
	}
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/submissions.zip", f.base, id))
	names, joined := zipParts(t, body)
	if names != "manifest.csv\n" || !strings.Contains(joined, "SECRET-DOC") ||
		!strings.Contains(joined, "実体はShokaiにもこのZIPにもありません") ||
		!strings.Contains(joined, "対象外（集約対象外）") || strings.Contains(joined, "MAIL-C") {
		t.Fatalf("collection ZIP names=%q\n%s", names, joined)
	}
	for _, suffix := range []string{"/export/package.json", "/export/answers.csv"} {
		_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d%s", f.base, id, suffix))
		if !strings.Contains(body, "SECRET-DOC") || !strings.Contains(body, hash) {
			t.Fatalf("%s missing reference", suffix)
		}
	}
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/package.json", f.base, id))
	for _, s := range []string{`"file_handoff": "reference"`, `"bytes_in_shokai": false`,
		`"hash_server_verified": false`, `"contents_frozen": false`} {
		if !strings.Contains(body, s) {
			t.Errorf("JSON missing %s", s)
		}
	}
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/package.zip", f.base, id))
	names, joined = zipParts(t, body)
	if strings.Contains(names, "SECRETREF") || !strings.Contains(joined, "実体はこのZIPにありません") {
		t.Fatalf("case ZIP names=%s", names)
	}

	// Admin exact-ID hiding: lookup shows no reference content, and
	// every later output is a tombstone.
	refID := subs[0].Links[0].ID
	code, body = f.post(t, "admin", "/admin/accidents/lookup", url.Values{
		"item_type": {"submission_reference"}, "item_id": {itoa(refID)}, "case_id": {itoa(id)}})
	want(t, "admin lookup", code, 200, body)
	if strings.Contains(body, "SECRET") || strings.Contains(body, hash) {
		t.Fatal("admin lookup leaked reference")
	}
	code, body = f.post(t, "admin", "/admin/accidents/hide", url.Values{
		"item_type": {"submission_reference"}, "item_id": {itoa(refID)}, "case_id": {itoa(id)},
		"reason_category": {"personal_data"}})
	want(t, "admin hide", code, 200, body)
	for _, suffix := range []string{"", "/aggregate", "/export/package.json", "/export/answers.csv", "/export/submissions.zip", "/export/package.zip"} {
		_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d%s", f.base, id, suffix))
		if strings.HasSuffix(suffix, ".zip") {
			_, body = zipParts(t, body)
		}
		if strings.Contains(body, "SECRETREF") || strings.Contains(body, "SECRET-DOC") {
			t.Fatalf("hidden reference in %s", suffix)
		}
		if !strings.Contains(body, "事故対応で非表示") && !strings.Contains(body, "hidden_at") {
			t.Fatalf("no tombstone in %s", suffix)
		}
	}

	// Final reference, external template endpoint, uploaded
	// template still possible.
	in, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindExternalIncoming, Title: "省照会",
		SenderOrgID: f.org["x"], OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"],
		Status: model.CaseInProgress, ResponseMethod: model.ResponseFile,
		RecipientOrg: []int64{f.org["b"]}})
	if err != nil {
		t.Fatal(err)
	}
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/attachments", in), url.Values{
		"attachment_mode": {"reference"}, "kind": {"original"}, "ref_route": {"email"},
		"ref_document_number": {"REQ-1"}, "ref_file_name": {"依頼.xlsx"}})
	want(t, "external original", code, 200, body)
	code, body = f.upload(t, "a", fmt.Sprintf("/cases/%d/attachments", in),
		url.Values{"kind": {"template"}}, []excFile{{"file", "保存様式.csv", "x"}})
	want(t, "uploaded template", code, 200, body)
	code, _ = f.upload(t, "a", fmt.Sprintf("/cases/%d/final-submission", in),
		url.Values{"submitted_at": {"2026-12-10T10:00"}, "method": {"mail"}},
		[]excFile{{"files", "final.csv", "bytes"}})
	want(t, "final bytes rejected", code, 400, "")
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/final-submission", in), url.Values{
		"submitted_at": {"2026-12-10T10:00"}, "method": {"external_system"}, "doc_number": {"環1"},
		"ref_route": {"national_system"}, "ref_document_number": {"NAT-1"},
		"ref_file_name": {"FINALREF.xlsx"}, "ref_sha256": {hash}})
	want(t, "final reference", code, 200, body)
	_, page := get(t, f.cl["b"], fmt.Sprintf("%s/cases/%d", f.base, in))
	if strings.Contains(page, "FINALREF") || strings.Contains(page, "NAT-1") {
		t.Fatal("recipient sees final reference")
	}

	// Draft edit can choose the exception; handoff text differs.
	draft, _ := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal, Title: "下書き",
		SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"],
		Status: model.CaseDraft, ResponseMethod: model.ResponseFile, RecipientOrg: []int64{f.org["b"]}})
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/edit", draft), url.Values{
		"title": {"下書き"}, "response_method": {"file"}, "file_handoff": {"upload"},
		"recipient_org_id": {itoa(f.org["b"])}, "owner_user_id": {itoa(f.user["a"])}})
	want(t, "edit policy", code, 200, body)
	if c, _ := f.store.GetCase(draft); c.FileHandoff != model.FileHandoffUpload {
		t.Fatalf("edited policy %s", c.FileHandoff)
	}
	refText := buildHandoffTexts(model.Case{ID: 1, Kind: model.CaseKindInternal, Title: "x",
		Status: model.CaseSent, ResponseMethod: model.ResponseFile, FileHandoff: model.FileHandoffReference},
		[]model.Recipient{{OrgName: "B", OrgKind: model.OrgKindInternal, Status: model.RecipientSent}}, "/cases/1")
	upText := buildHandoffTexts(model.Case{ID: 1, Kind: model.CaseKindInternal, Title: "x",
		Status: model.CaseSent, ResponseMethod: model.ResponseFile, FileHandoff: model.FileHandoffUpload},
		[]model.Recipient{{OrgName: "B", OrgKind: model.OrgKindInternal, Status: model.RecipientSent}}, "/cases/1")
	if !strings.Contains(refText.Announcement+refText.Reminder, "実際の既存経路で提出") ||
		!strings.Contains(upText.Announcement, "アップロード例外") {
		t.Fatal("handoff policy text")
	}
}
