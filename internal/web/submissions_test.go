package web

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
)

func TestValidateStorageLocation(t *testing.T) {
	for _, s := range []string{`\\server\share\folder\file.xlsx`, "https://example.jp/a.xlsx", "http://intranet/a", "file://server/share/a.xlsx", "file:///tmp/a.csv"} {
		if _, err := validateStorageLocation(s); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, s := range []string{"javascript:alert(1)", "data:text/plain,x", "ftp://x/a", "https://user:pass@example.jp/a", `\\server`, "https://example.jp/a b", "C:\\tmp\\a.xlsx"} {
		if _, err := validateStorageLocation(s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestFileSubmissionFlowsAndPrivacy(t *testing.T) {
	t.Setenv("SHOKAI_DEV_AUTH", "")
	st, _ := store.Open(filepath.Join(t.TempDir(), "x.db"))
	defer st.Close()
	hash, _ := auth.HashPassword(testPassword)
	org := func(name, code, kind string) int64 {
		id, err := st.CreateOrganizationFull(model.Organization{Name: name, Code: code, Kind: kind, Active: true})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a, b, cOrg, d, ext := org("企画係", "a", "internal"), org("廃棄物/対策課", "b", "internal"), org("人事課", "c", "internal"), org("監査課", "d", "internal"), org("市", "e", "external")
	users := map[string]int64{}
	for _, u := range []struct {
		org         int64
		name, email string
	}{{a, "owner", "a@x.jp"}, {b, "bee", "b@x.jp"}, {cOrg, "cee", "c@x.jp"}, {d, "watcher", "d@x.jp"}} {
		users[u.email], _ = st.CreateUser(u.org, u.name, u.email, model.RoleStaff, hash, false)
	}
	srv, _ := New(st)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	login := func(email string) *http.Client {
		jar, _ := cookiejar.New(nil)
		cl := &http.Client{Jar: jar}
		_, body := get(t, cl, ts.URL+"/login")
		tok := csrfFieldRe.FindStringSubmatch(body)[1]
		resp, _ := cl.PostForm(ts.URL+"/login", url.Values{"login_id": {email}, "password": {testPassword}, "csrf_token": {tok}})
		resp.Body.Close()
		return cl
	}
	owner, bee, cee, watcher := login("a@x.jp"), login("b@x.jp"), login("c@x.jp"), login("d@x.jp")
	token := func(cl *http.Client) string {
		_, body := get(t, cl, ts.URL+"/cases")
		return csrfFieldRe.FindStringSubmatch(body)[1]
	}
	post := func(cl *http.Client, path string, v url.Values) (int, string) {
		v.Set("csrf_token", token(cl))
		freshScreenTokens(st, path, v)
		resp, err := cl.PostForm(ts.URL+path, v)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		x, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(x)
	}
	upload := func(cl *http.Client, path string, fields map[string]string, files map[string]string) (int, string) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("csrf_token", token(cl))
		for k, v := range fields {
			_ = mw.WriteField(k, v)
		}
		for name, body := range files {
			w, _ := mw.CreateFormFile("files", name)
			_, _ = w.Write([]byte(body))
		}
		mw.Close()
		req, _ := http.NewRequest("POST", ts.URL+path, &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		x, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(x)
	}

	// Browser default: no questions required.
	code, body := post(owner, "/cases", url.Values{"kind": {"internal"}, "response_method": {"file"}, "file_handoff": {"upload"}, "title": {"令和8年度 ファイル調査"}, "deadline": {"2026-12-31"}, "recipient_org_id": {itoa(b), itoa(cOrg)}, "is_periodic": {"1"}})
	if code != 200 || !strings.Contains(body, "Shokaiへ実体も置ける（例外）") {
		t.Fatalf("create %d %s", code, body)
	}
	cases, _ := st.ListCases("", a, users["a@x.jp"])
	caseID := cases[0].ID
	if cases[0].IsForm() {
		t.Fatal("not file")
	}
	_, _ = st.AddWatcher(caseID, users["d@x.jp"], users["a@x.jp"])
	recs, _ := st.ListRecipients(caseID)
	var recB, recC model.Recipient
	for _, r := range recs {
		if r.OrgID == b {
			recB = r
		} else {
			recC = r
		}
	}
	pathB := fmt.Sprintf("/cases/%d/recipients/%d/answer", caseID, recB.ID)
	if code, _ := upload(bee, pathB, nil, map[string]string{"bad.exe": "x"}); code != 400 {
		t.Fatalf("exe %d", code)
	}
	if code, _ := post(bee, pathB, url.Values{"link_location": {"javascript:alert(1)"}}); code != 400 {
		t.Fatalf("js %d", code)
	}
	if code, _ := post(bee, pathB, url.Values{}); code != 400 {
		t.Fatalf("empty %d", code)
	}
	code, _ = upload(bee, pathB, map[string]string{"note": "SECRET-NOTE", "link_location": `\\server\share\SECRET.xlsx`, "link_label": "共有"},
		map[string]string{"SECRET-answer.csv": "a,1\n", "second.txt": "two"})
	if code != 200 {
		t.Fatalf("submit %d", code)
	}
	subs, _ := st.ListSubmissionsForRecipient(recB.ID)
	if len(subs) != 1 || len(subs[0].Files) != 2 || len(subs[0].Links) != 1 {
		t.Fatalf("subs %+v", subs)
	}
	sum := sha256.Sum256([]byte("a,1\n"))
	foundHash := false
	var secretFile model.SubmissionFile
	for _, f := range subs[0].Files {
		if f.SHA256 == hex.EncodeToString(sum[:]) {
			foundHash = true
			secretFile = f
		}
	}
	if !foundHash {
		t.Fatal("hash")
	}
	rec, _ := st.GetRecipient(recB.ID)
	if rec.Status != model.RecipientAnswered {
		t.Fatal(rec.Status)
	}
	_, body = get(t, owner, ts.URL+"/notifications")
	if !strings.Contains(body, "ファイル調査") {
		t.Fatal("notification")
	}
	download := fmt.Sprintf("%s/cases/%d/recipients/%d/submission-files/%d/download", ts.URL, caseID, recB.ID, secretFile.ID)
	for _, cl := range []*http.Client{owner, bee} {
		if code, body = get(t, cl, download); code != 200 || body != "a,1\n" {
			t.Fatalf("download %d %q", code, body)
		}
	}
	for _, cl := range []*http.Client{cee, watcher} {
		if code, _ = get(t, cl, download); code != 404 {
			t.Fatalf("private download %d", code)
		}
		for _, suffix := range []string{"", "/aggregate", "/export/package.json", "/export/answers.csv"} {
			_, body = get(t, cl, fmt.Sprintf("%s/cases/%d%s", ts.URL, caseID, suffix))
			if strings.Contains(body, "SECRET") {
				t.Fatalf("leak %s", suffix)
			}
		}
		_, body = get(t, cl, ts.URL+"/export/all.json")
		if strings.Contains(body, "SECRET") {
			t.Fatal("full export leak")
		}
	}
	// 回答済の間は自己訂正できるが、確認中は閉じる (exceptions_test.go
	// covers the windows in full).
	post(owner, fmt.Sprintf("/cases/%d/recipients/%d/status", caseID, recB.ID), url.Values{"status": {"reviewing"}})
	if code, _ := post(bee, pathB, url.Values{"link_location": {"https://example.jp/again.xlsx"}}); code != 403 {
		t.Fatalf("resubmit while reviewing %d", code)
	}
	post(owner, fmt.Sprintf("/cases/%d/recipients/%d/status", caseID, recB.ID), url.Values{"status": {"returned"}, "reason": {"数字を直してください"}})
	// The screen's set marker with nothing kept removes the whole
	// previous set; without it everything would carry forward.
	upload(bee, pathB, map[string]string{"note": "v2", "submission_set": "1"}, map[string]string{"../latest.csv": "latest"})
	subs, _ = st.ListSubmissionsForRecipient(recB.ID)
	if len(subs) != 2 || subs[1].Version != 2 {
		t.Fatalf("v2 %+v", subs)
	}
	if code, body = get(t, owner, download); code != 200 || body != "a,1\n" {
		t.Fatal("old version lost")
	}
	// Link-only other recipient, then owner ZIP.
	post(cee, fmt.Sprintf("/cases/%d/recipients/%d/answer", caseID, recC.ID), url.Values{"link_location": {`\\server\share\cee.xlsx`}})
	resp, _ := owner.Get(fmt.Sprintf("%s/cases/%d/export/submissions.zip", ts.URL, caseID))
	zb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(zb), int64(len(zb)))
	if err != nil {
		t.Fatal(err)
	}
	var names, manifest string
	for _, f := range zr.File {
		names += f.Name + "\n"
		if strings.Contains(f.Name, "..") {
			t.Fatalf("unsafe zip %s", f.Name)
		}
		if f.Name == "manifest.csv" {
			rc, _ := f.Open()
			x, _ := io.ReadAll(rc)
			rc.Close()
			manifest = string(x)
		}
	}
	if !strings.Contains(names, "latest.csv") || strings.Contains(names, "SECRET-answer") || !strings.Contains(manifest, `\\server\share\cee.xlsx`) {
		t.Fatalf("zip names=%s manifest=%s", names, manifest)
	}
	if code, _ := get(t, cee, fmt.Sprintf("%s/cases/%d/export/submissions.zip", ts.URL, caseID)); code != 404 {
		t.Fatalf("zip privacy %d", code)
	}
	// Periodic previous submission is offered to same unit.
	next, _ := st.CreateNextEdition(caseID, users["a@x.jp"])
	_ = st.IssueCase(next)
	nrecs, _ := st.ListRecipients(next)
	for _, r := range nrecs {
		if r.OrgID == b {
			_, body = get(t, bee, fmt.Sprintf("%s/cases/%d/recipients/%d/answer", ts.URL, next, r.ID))
			if !strings.Contains(body, "前回分の提出") || !strings.Contains(body, "latest.csv") {
				t.Fatal("previous submission")
			}
		}
	}
	// Mode cannot change after responses (incoming remains editable state).
	inID, _ := st.CreateCase(store.NewCase{Kind: "external_incoming", Title: "incoming", SenderOrgID: ext, OwnerOrgID: a, OwnerUserID: users["a@x.jp"], Status: "in_progress", ResponseMethod: "file", RecipientOrg: []int64{b}})
	irecs, _ := st.ListRecipients(inID)
	_, _ = st.CreateSubmission(irecs[0].ID, users["b@x.jp"], "", false, nil, []model.SubmissionLink{{ExternalFileReference: model.ExternalFileReference{Location: "https://example.jp/a.xlsx"}}})
	if code, _ := post(owner, fmt.Sprintf("/cases/%d/edit", inID), url.Values{"title": {"incoming"}, "response_method": {"form"}, "q1_label": {"q"}, "q1_type": {"text"}, "recipient_org_id": {itoa(b)}}); code != 400 {
		t.Fatalf("mode change %d", code)
	}
	// Optional form still aggregates.
	formID, _ := st.CreateCase(store.NewCase{Kind: "internal", Title: "定型数値", SenderOrgID: a, OwnerOrgID: a, OwnerUserID: users["a@x.jp"], Status: "sent", ResponseMethod: "form", RecipientOrg: []int64{b}, Questions: []model.Question{{Label: "件数", Type: "number", Required: true}}})
	frecs, _ := st.ListRecipients(formID)
	qs, _ := st.ListQuestions(formID)
	post(bee, fmt.Sprintf("/cases/%d/recipients/%d/answer", formID, frecs[0].ID), url.Values{"action": {"submit"}, fmt.Sprintf("q_%d", qs[0].ID): {"12"}})
	_, body = get(t, owner, fmt.Sprintf("%s/cases/%d/aggregate?scope=all", ts.URL, formID))
	if !strings.Contains(body, "合計：12") {
		t.Fatal("form aggregate")
	}
	// Proxy file registration and audit.
	extID, _ := insertLegacyOutgoingCase(st, store.NewCase{Kind: "external_outgoing", Title: "市調査", SenderOrgID: a, OwnerOrgID: a, OwnerUserID: users["a@x.jp"], Status: "sent", ResponseMethod: "file", RecipientOrg: []int64{ext}})
	erecs, _ := st.ListRecipients(extID)
	post(owner, fmt.Sprintf("/cases/%d/recipients/%d/answer", extID, erecs[0].ID), url.Values{"received_at": {"2026-12-10T09:30"}, "received_method": {"mail"}, "ref_route": {"email"}, "ref_document_number": {"市メール-1"}, "ref_file_name": {"city.csv"}})
	esubs, _ := st.ListSubmissionsForRecipient(erecs[0].ID)
	_, body = get(t, owner, fmt.Sprintf("%s/cases/%d", ts.URL, extID))
	if len(esubs) != 1 || !esubs[0].Proxy || !strings.Contains(body, "代理記録（第1版）") {
		t.Fatal("proxy")
	}
}
