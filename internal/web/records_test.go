package web

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
)

// 0022 end to end: form versions and correction reasons, aggregation
// scopes, link policy, final submission privacy, case ZIP, and the
// filterable audit log with source IP.

func (f *excFixture) admin(t *testing.T) *http.Client {
	t.Helper()
	hash, _ := auth.HashPassword(testPassword)
	if _, err := f.store.CreateUser(f.org["w"], "管理者", "admin@x.jp", model.RoleAdmin, hash, false); err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	cl := &http.Client{Jar: jar}
	_, body := get(t, cl, f.base+"/login")
	tok := csrfFieldRe.FindStringSubmatch(body)[1]
	resp, _ := cl.PostForm(f.base+"/login", url.Values{"login_id": {"admin@x.jp"}, "password": {testPassword}, "csrf_token": {tok}})
	resp.Body.Close()
	return cl
}

func mustSubs(t *testing.T, f *excFixture, id int64) []model.Submission {
	t.Helper()
	subs, err := f.store.ListSubmissionsForCase(id)
	if err != nil {
		t.Fatal(err)
	}
	return subs
}

func TestFormVersionsScopesAndLinkPolicy(t *testing.T) {
	f := newExcFixture(t)
	id, err := f.store.CreateCase(store.NewCase{Kind: "internal", Title: "定型", SenderOrgID: f.org["a"],
		OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"], Status: "sent", ResponseMethod: "form",
		RecipientOrg: []int64{f.org["b"], f.org["c"], f.org["d"], f.org["e"]},
		Questions:    []model.Question{{Label: "件数", Type: "number", Required: true}}})
	if err != nil {
		t.Fatal(err)
	}
	rec := f.recs(t, id)
	qs, _ := f.store.ListQuestions(id)
	q := fmt.Sprintf("q_%d", qs[0].ID)
	f.post(t, "b", answerPath(id, rec["b"].ID), url.Values{"action": {"submit"}, q: {"10"}})
	// Self-correction while answered, reason mandatory.
	code, body := f.post(t, "b", answerPath(id, rec["b"].ID), url.Values{"action": {"submit"}, q: {"12"}})
	want(t, "reasonless correction", code, 400, body)
	code, body = f.post(t, "b", answerPath(id, rec["b"].ID),
		url.Values{"action": {"submit"}, q: {"12"}, "correction_reason": {"二重計上を修正"}})
	want(t, "correction", code, 200, body)
	// A draft beside it is private and not a version.
	f.post(t, "b", answerPath(id, rec["b"].ID), url.Values{"action": {"draft"}, q: {"999"}})
	vs, _ := f.store.ListFormSubmissionsForRecipient(rec["b"].ID)
	if len(vs) != 2 || vs[0].Values[qs[0].ID] != "10" || vs[1].CorrectionReason != "二重計上を修正" {
		t.Fatalf("versions %+v", vs)
	}
	if r, _ := f.store.GetRecipient(rec["b"].ID); r.Status != model.RecipientAnswered {
		t.Fatalf("draft un-submitted the row: %s", r.Status)
	}
	_, body = get(t, f.cl["b"], f.base+answerPath(id, rec["b"].ID))
	if !strings.Contains(body, "第1版") || !strings.Contains(body, "二重計上を修正") {
		t.Fatal("version history missing")
	}
	// Correction reasons are not case-public.
	_, body = get(t, f.cl["c"], fmt.Sprintf("%s/cases/%d", f.base, id))
	if strings.Contains(body, "二重計上を修正") {
		t.Fatal("correction reason leaked to another recipient")
	}

	f.post(t, "c", answerPath(id, rec["c"].ID), url.Values{"action": {"submit"}, q: {"100"}})
	f.post(t, "d", answerPath(id, rec["d"].ID), url.Values{"action": {"submit"}, q: {"1000"}})
	f.post(t, "e", answerPath(id, rec["e"].ID), url.Values{"action": {"submit"}, q: {"10000"}})
	_ = f.store.UpdateRecipientStatus(rec["b"].ID, model.RecipientDone)
	_ = f.store.UpdateRecipientStatus(rec["d"].ID, model.RecipientReturned)
	_ = f.store.SetRecipientStatusWithReason(rec["e"].ID, model.RecipientExcluded, "対象外", f.user["a"])
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/aggregate", f.base, id))
	if !strings.Contains(body, "完了分のみ（既定）　1件") || !strings.Contains(body, "合計：12") ||
		!strings.Contains(body, "差し戻し1件") {
		t.Fatalf("default scope:\n%s", body)
	}
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/aggregate?scope=all", f.base, id))
	if !strings.Contains(body, "合計：112") || strings.Contains(body, "合計：1112") || strings.Contains(body, "合計：11112") {
		t.Fatalf("all scope must exclude returned/excluded:\n%s", body)
	}

	// Old files-only policy becomes the explicit upload exception,
	// which may still record an external reference.
	no := false
	fileID, _ := f.store.CreateCase(store.NewCase{Kind: "internal", Title: "アップロード例外", SenderOrgID: f.org["a"],
		OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"], Status: "sent", ResponseMethod: "file",
		LinksAllowed: &no, RecipientOrg: []int64{f.org["b"]}})
	if c, _ := f.store.GetCase(fileID); c.FileHandoff != model.FileHandoffUpload {
		t.Fatalf("old files-only policy = %s", c.FileHandoff)
	}
	frec := f.recs(t, fileID)
	code, body = f.post(t, "b", answerPath(fileID, frec["b"].ID),
		url.Values{"link_location": {"https://example.jp/x.xlsx"}})
	want(t, "reference on upload exception", code, 200, body)
	_, body = get(t, f.cl["b"], f.base+answerPath(fileID, frec["b"].ID))
	if !strings.Contains(body, "アップロード例外") {
		t.Fatal("policy not stated")
	}
	okID, rec2 := f.caseTo(t, "参照標準", "b")
	f.post(t, "b", answerPath(okID, rec2["b"].ID), url.Values{"link_location": {"https://example.jp/x.xlsx"}})
	for _, path := range []string{fmt.Sprintf("/cases/%d", okID), fmt.Sprintf("/cases/%d/aggregate", okID),
		answerPath(okID, rec2["b"].ID)} {
		_, body = get(t, f.cl["a"], f.base+path)
		if strings.Contains(body, "example.jp/x.xlsx") && !strings.Contains(body, "内容未固定") {
			t.Fatalf("%s link without 内容未固定", path)
		}
	}
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/answers.csv", f.base, okID))
	if !strings.Contains(body, "内容未固定") {
		t.Fatal("CSV link label")
	}

	// External form proxy: received facts required and recorded.
	extID, _ := insertLegacyOutgoingCase(f.store, store.NewCase{Kind: "external_outgoing", Title: "市調査", SenderOrgID: f.org["a"],
		OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"], Status: "sent", ResponseMethod: "form",
		RecipientOrg: []int64{f.org["x"]}, Questions: []model.Question{{Label: "件数", Type: "number", Required: true}}})
	erec := f.recs(t, extID)
	eqs, _ := f.store.ListQuestions(extID)
	eq := fmt.Sprintf("q_%d", eqs[0].ID)
	code, _ = f.post(t, "a", answerPath(extID, erec["x"].ID), url.Values{"action": {"submit"}, eq: {"5"}})
	want(t, "proxy without received facts", code, 400, "")
	code, body = f.post(t, "a", answerPath(extID, erec["x"].ID), url.Values{"action": {"submit"}, eq: {"5"},
		"received_at": {"2026-12-10T09:30"}, "received_method": {"mail"}})
	want(t, "proxy", code, 200, body)
	vs, _ = f.store.ListFormSubmissionsForRecipient(erec["x"].ID)
	if len(vs) != 1 || !vs[0].Proxy || vs[0].ReceivedMethod != "mail" || vs[0].ReceivedAt.IsZero() {
		t.Fatalf("proxy version %+v", vs)
	}
}

func TestFinalSubmissionAndCaseZIP(t *testing.T) {
	f := newExcFixture(t)
	id, err := f.store.CreateCase(store.NewCase{Kind: "external_incoming", Title: "省照会", SenderOrgID: f.org["x"],
		OwnerOrgID: f.org["a"], OwnerUserID: f.user["a"], Status: "in_progress", ResponseMethod: "file", FileHandoff: model.FileHandoffUpload,
		Deadline: "2027-01-31", DeadlineTime: "17:00", InternalDeadline: "2027-01-20", InternalDeadlineTime: "12:00",
		RecipientOrg: []int64{f.org["b"], f.org["c"]}})
	if err != nil {
		t.Fatal(err)
	}
	rec := f.recs(t, id)
	_, _ = f.store.AddWatcher(id, f.user["w"], f.user["a"])
	// Templates current/old and an original, via the upload route.
	uploadAtt := func(name, kind, body string) {
		code, resp := f.upload(t, "a", fmt.Sprintf("/cases/%d/attachments", id),
			url.Values{"kind": {kind}}, []excFile{{"file", name, body}})
		want(t, "attachment "+name, code, 200, resp)
	}
	uploadAtt("form-v1.csv", "template", "old")
	uploadAtt("request.csv", "original", "original")
	atts, _ := f.store.ListAttachments(id)
	code, body := f.upload(t, "a", fmt.Sprintf("/cases/%d/attachments", id),
		url.Values{"kind": {"template"}, "replaces_attachment_id": {fmt.Sprint(atts[0].ID)},
			"replacement_reason": {"列を追加"}}, []excFile{{"file", "form-v2.csv", "new"}})
	want(t, "replacement", code, 200, body)

	f.upload(t, "b", answerPath(id, rec["b"].ID), url.Values{}, []excFile{{"files", "b-secret.csv", "b1"}})
	f.upload(t, "b", answerPath(id, rec["b"].ID), url.Values{}, []excFile{{"files", "b-secret-v2.csv", "b2"}})
	f.upload(t, "c", answerPath(id, rec["c"].ID), url.Values{}, []excFile{{"files", "hidden-secretXYZ.csv", "hidden-bytesXYZ"}})
	f.post(t, "b", fmt.Sprintf("/cases/%d/recipients/%d/comments", id, rec["b"].ID),
		url.Values{"body": {"質疑の秘密"}})
	f.post(t, "a", fmt.Sprintf("/cases/%d/notices", id), url.Values{"body": {"共通の連絡"}})
	// A hidden comment: tombstone only in the package.
	hiddenID, _ := f.store.AddComment(id, f.user["a"], "個人情報の誤投稿XYZ")
	admin := f.admin(t)
	_ = admin
	var adminID int64
	users, _ := f.store.ListUsers()
	for _, u := range users {
		if u.Email == "admin@x.jp" {
			adminID = u.ID
		}
	}
	if _, err := f.store.HideAccidentItem(adminID, store.AccidentComment, hiddenID, id, model.HidePersonalData); err != nil {
		t.Fatal(err)
	}
	for _, v := range mustSubs(t, f, id) {
		if v.CaseRecipientID == rec["c"].ID {
			if _, err := f.store.HideAccidentItem(adminID, store.AccidentSubmissionFile, v.Files[0].ID, id, model.HidePersonalData); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Final submission: recipient cannot record or read contents.
	code, _ = f.upload(t, "b", fmt.Sprintf("/cases/%d/final-submission", id),
		url.Values{"submitted_at": {"2026-12-10T10:00"}, "method": {"mail"}},
		[]excFile{{"files", "final.csv", "all"}})
	want(t, "recipient recording final", code, 404, "")
	code, body = f.upload(t, "a", fmt.Sprintf("/cases/%d/final-submission", id),
		url.Values{"submitted_at": {"2026-12-10T10:00"}, "method": {"external_system"},
			"doc_number": {"環第123号"}, "note": {"取りまとめメモ"}},
		[]excFile{{"files", "final.csv", "consolidated"}})
	want(t, "final", code, 200, body)
	finals, _ := f.store.ListFinalSubmissions(id)
	if len(finals) != 1 || finals[0].DocNumber != "環第123号" || len(finals[0].Files) != 1 {
		t.Fatalf("finals %+v", finals)
	}
	for _, who := range []string{"b", "w"} {
		_, body = get(t, f.cl[who], fmt.Sprintf("%s/cases/%d", f.base, id))
		if !strings.Contains(body, "環第123号") || strings.Contains(body, "final.csv") ||
			strings.Contains(body, "取りまとめメモ") || strings.Contains(body, finals[0].Files[0].SHA256) {
			t.Fatalf("%s final visibility", who)
		}
		code, _ := get(t, f.cl[who], fmt.Sprintf("%s/cases/%d/final-submission-files/%d/download",
			f.base, id, finals[0].Files[0].ID))
		want(t, who+" final download", code, 404, "")
		code, _ = get(t, f.cl[who], fmt.Sprintf("%s/cases/%d/export/package.zip", f.base, id))
		want(t, who+" case ZIP", code, 404, "")
	}

	code, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/package.zip", f.base, id))
	want(t, "ZIP", code, 200, "")
	zr, err := zip.NewReader(bytes.NewReader([]byte(body)), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, zf := range zr.File {
		rc, _ := zf.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		files[zf.Name] = string(b)
	}
	joined := ""
	for name, b := range files {
		joined += name + "\n" + b + "\n"
	}
	for _, wantText := range []string{"manifest.csv", "case.json", "case.csv", "recipients.csv",
		"history.csv", "comments.csv", "template-current", "template-old", "attachments/original",
		"b-secret.csv", "b-secret-v2.csv", "/v1/", "/v2/", "質疑の秘密", "共通の連絡", "final-submission/v1", "環第123号",
		"事故対応で非表示", "2027-01-31 17:00", finals[0].Files[0].SHA256} {
		if !strings.Contains(joined, wantText) {
			t.Errorf("ZIP missing %q", wantText)
		}
	}
	if strings.Contains(joined, "個人情報の誤投稿XYZ") || strings.Contains(joined, "hidden-secretXYZ") || strings.Contains(joined, "hidden-bytesXYZ") {
		t.Fatal("hidden comment in ZIP")
	}
	if strings.Contains(files["case.json"], "source_ip") || strings.Contains(joined, "draft_value") {
		t.Fatal("IP or draft in ZIP")
	}

	// Hash mismatch, then a missing live file, fail whole.
	subs, _ := f.store.ListSubmissionsForCase(id)
	livePath := f.store.AttachmentFilePath(id, subs[0].Files[0].StorageName)
	original, _ := os.ReadFile(livePath)
	_ = os.WriteFile(livePath, []byte("tampered"), 0o644)
	code, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/package.zip", f.base, id))
	want(t, "hash mismatch ZIP", code, 500, body)
	if !strings.Contains(body, "SHA-256") {
		t.Fatalf("hash message %s", body)
	}
	_ = os.WriteFile(livePath, original, 0o644)
	_ = os.Remove(livePath)
	code, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/export/package.zip", f.base, id))
	want(t, "missing file ZIP", code, 500, body)
	if !strings.Contains(body, "作成しませんでした") {
		t.Fatalf("missing message %s", body)
	}
}

func TestAuditScreenFiltersCSVAndIP(t *testing.T) {
	f := newExcFixture(t)
	admin := f.admin(t)
	id, rec := f.caseTo(t, "件名は監査に出ない案件", "b")
	// A real audited request with a spoofed forwarded header.
	v := url.Values{"deadline_override": {"2027-02-01"}, "reason": {"移行"}, "csrf_token": {f.token(t, f.cl["a"])}}
	req, _ := http.NewRequest("POST", fmt.Sprintf("%s/cases/%d/recipients/%d/deadline-override", f.base, id, rec["b"].ID), strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Forwarded-For", "203.0.113.99")
	resp, err := f.cl["a"].Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	_ = f.store.Audit(f.user["b"], "case.status", "case", id, "CLIの記録")

	c, _ := f.store.GetCase(id)
	_, body := get(t, admin, fmt.Sprintf("%s/audit?case=%s", f.base, c.UID()))
	if strings.Contains(body, "CLIの記録") || strings.Contains(body, "127.0.0.1") {
		t.Fatal("invisible case audit leaked to admin")
	}
	users, _ := f.store.ListUsers()
	for _, u := range users {
		if u.Email == "admin@x.jp" {
			_, _ = f.store.AddWatcher(id, u.ID, f.user["a"])
		}
	}
	_, body = get(t, admin, fmt.Sprintf("%s/audit?case=%s", f.base, c.UID()))
	if !strings.Contains(body, "127.0.0.1") || strings.Contains(body, "203.0.113.99") {
		t.Fatalf("source IP:\n%s", body)
	}
	if strings.Contains(body, "件名は監査に出ない案件") {
		t.Fatal("audit screen joined the case title")
	}
	_, body = get(t, admin, fmt.Sprintf("%s/audit?case=%s&action=case.status", f.base, c.UID()))
	if !strings.Contains(body, "CLIの記録") || strings.Contains(body, "例外期限") {
		t.Fatalf("action filter:\n%s", body)
	}
	_, body = get(t, admin, fmt.Sprintf("%s/audit/export.csv?case=%s", f.base, c.UID()))
	if !strings.Contains(body, "送信元IP") || !strings.Contains(body, "127.0.0.1") ||
		strings.Contains(body, "件名は監査に出ない案件") {
		t.Fatalf("CSV:\n%s", body)
	}
	today := time.Now().In(jst).Format("2006-01-02")
	_, body = get(t, admin, fmt.Sprintf("%s/audit?case=%s&actor=%d&from=%s&to=%s", f.base, c.UID(), f.user["b"], today, today))
	if !strings.Contains(body, "CLIの記録") || strings.Contains(body, "127.0.0.1") {
		t.Fatalf("actor/period filter:\n%s", body)
	}
	_, body = get(t, admin, fmt.Sprintf("%s/audit?case=%s&from=2999-01-01", f.base, c.UID()))
	if strings.Contains(body, "CLIの記録") {
		t.Fatal("future period included rows")
	}
	for i := 0; i < 101; i++ {
		_ = f.store.Audit(f.user["a"], "page.test", "case", id, fmt.Sprintf("頁%d", i))
	}
	_, body = get(t, admin, fmt.Sprintf("%s/audit?case=%s&action=page.test&page=2", f.base, c.UID()))
	if !strings.Contains(body, "101件") || !strings.Contains(body, "頁0") || strings.Contains(body, "頁100") {
		t.Fatalf("pagination:\n%s", body)
	}
	if code, _ := get(t, f.cl["a"], f.base+"/audit"); code != 403 {
		t.Fatalf("non-admin audit %d", code)
	}
	// Exception deadline over HTTP, reason required.
	recs, _ := f.store.ListRecipients(id)
	path := fmt.Sprintf("/cases/%d/recipients/%d/deadline-override", id, recs[0].ID)
	code, _ := f.post(t, "a", path, url.Values{"deadline_override": {"2027-03-01"}})
	want(t, "override without reason", code, 400, "")
	code, body = f.post(t, "b", path, url.Values{"deadline_override": {"2027-03-01"}, "reason": {"自分で"}})
	want(t, "recipient setting own override", code, 404, body)
	code, body = f.post(t, "a", path, url.Values{"deadline_override": {"2027-03-01"},
		"deadline_override_time": {"09:00"}, "reason": {"移行のため"}})
	want(t, "override", code, 200, body)
	if !strings.Contains(body, "例外期限 2027-03-01 09:00") {
		t.Fatal("override not shown")
	}
}
