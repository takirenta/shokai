package web

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
)

// Accident exit over HTTP: the administrator hides by reported ID
// without ever seeing a title, filename or body; every output shows
// the tombstone only; a deleted attachment comes back through the
// formal path; an orphaned case moves by UID.

func accAdmin(t *testing.T, f *excFixture) {
	t.Helper()
	hash, _ := auth.HashPassword(testPassword)
	id, err := f.store.CreateUser(f.org["w"], "管理者", "admin@x.jp", model.RoleAdmin, hash, false)
	if err != nil {
		t.Fatal(err)
	}
	f.user["admin"] = id
	jar, _ := cookiejar.New(nil)
	cl := &http.Client{Jar: jar}
	_, body := get(t, cl, f.base+"/login")
	tok := csrfFieldRe.FindStringSubmatch(body)[1]
	resp, _ := cl.PostForm(f.base+"/login", url.Values{"login_id": {"admin@x.jp"}, "password": {testPassword}, "csrf_token": {tok}})
	resp.Body.Close()
	f.cl["admin"] = cl
}

func noSecrets(t *testing.T, what, body string) {
	t.Helper()
	for _, s := range []string{"SECRETNAME", "SECRETBODY", "SECRETCOMMENT", "SECRETTHREAD"} {
		if strings.Contains(body, s) {
			t.Errorf("%s leaks %s", what, s)
		}
	}
}

func TestAccidentHidingOutputsRestoreAndReassign(t *testing.T) {
	f := newExcFixture(t)
	accAdmin(t, f)
	id, rec := f.caseToUpload(t, "件名SECRETTITLE", "b", "c")
	path := answerPath(id, rec["b"].ID)
	code, body := f.upload(t, "b", path, nil, []excFile{{"files", "SECRETNAME.csv", "SECRETBODY\n"}, {"files", "normal.csv", "ok\n"}})
	want(t, "v1", code, 200, body)
	if !strings.Contains(body, "提出ファイルID") {
		t.Fatal("no report reference on the receipt")
	}
	// v2 carries both forward by adding one more file.
	code, body = f.upload(t, "b", path, nil, []excFile{{"files", "extra.txt", "x"}})
	want(t, "v2", code, 200, body)
	subs, _ := f.store.ListSubmissionsForRecipient(rec["b"].ID)
	var secretIDs []int64
	var secretHash, secretStorage string
	for _, s := range subs {
		for _, file := range s.Files {
			if file.FileName == "SECRETNAME.csv" {
				secretIDs = append(secretIDs, file.ID)
				secretHash, secretStorage = file.SHA256, file.StorageName
			}
		}
	}
	if len(secretIDs) != 2 {
		t.Fatalf("secret rows %v", secretIDs)
	}
	cid, _ := f.store.AddComment(id, f.user["b"], "SECRETCOMMENT")
	tid, _ := f.store.AddAssignmentComment(id, rec["b"].ID, f.user["b"], "SECRETTHREAD")

	// Non-administrators get nothing.
	if code, _ := get(t, f.cl["a"], f.base+"/admin/accidents"); code != 403 {
		t.Fatalf("staff accidents page %d", code)
	}
	code, _ = f.post(t, "a", "/admin/accidents/hide", url.Values{
		"item_type": {"submission_file"}, "item_id": {itoa(secretIDs[0])},
		"case_id": {itoa(id)}, "reason_category": {"personal_data"}})
	want(t, "staff hide", code, 403, "")

	// The administrator's lookup: structural facts only.
	code, body = f.post(t, "admin", "/admin/accidents/lookup", url.Values{
		"item_type": {"submission_file"}, "item_id": {itoa(secretIDs[0])}, "case_id": {itoa(id)}})
	want(t, "lookup", code, 200, body)
	noSecrets(t, "admin lookup", body)
	if strings.Contains(body, "SECRETTITLE") || strings.Contains(body, secretHash) || strings.Contains(body, secretStorage) {
		t.Fatal("admin lookup shows title/hash/storage")
	}
	if !strings.Contains(body, "一致するファイル・外部参照（提出・最終提出）は 2 行") {
		t.Fatalf("lookup affected rows: %s", body)
	}
	// No category, no hide.
	code, body = f.post(t, "admin", "/admin/accidents/hide", url.Values{
		"item_type": {"submission_file"}, "item_id": {itoa(secretIDs[0])}, "case_id": {itoa(id)}})
	if !strings.Contains(body, "理由分類を選んでください") {
		t.Fatal("hide without category")
	}
	for _, h := range []struct {
		typ string
		id  int64
	}{{"submission_file", secretIDs[0]}, {"comment", cid}, {"comment", tid}} {
		code, body = f.post(t, "admin", "/admin/accidents/hide", url.Values{
			"item_type": {h.typ}, "item_id": {itoa(h.id)}, "case_id": {itoa(id)},
			"reason_category": {"personal_data"}})
		want(t, "hide "+h.typ, code, 200, body)
		noSecrets(t, "hide result", body)
	}

	// UI: detail (owner and submitter), submission screen.
	for _, who := range []string{"a", "b"} {
		_, body = get(t, f.cl[who], fmt.Sprintf("%s/cases/%d", f.base, id))
		noSecrets(t, "detail "+who, body)
		if !strings.Contains(body, "事故対応で非表示（理由分類：個人情報の誤掲載") {
			t.Errorf("detail %s has no tombstone", who)
		}
	}
	_, body = get(t, f.cl["b"], f.base+path)
	noSecrets(t, "submission screen", body)
	if strings.Contains(body, secretHash) {
		t.Fatal("submission screen shows hidden hash")
	}
	// Downloads of both versions are gone.
	for _, fid := range secretIDs {
		code, _ = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/recipients/%d/submission-files/%d/download", f.base, id, rec["b"].ID, fid))
		if code != 404 {
			t.Fatalf("hidden download %d", code)
		}
	}
	// ZIP: manifest tombstone, no bytes, live files still there.
	resp, err := f.cl["a"].Get(fmt.Sprintf("%s/cases/%d/export/submissions.zip", f.base, id))
	if err != nil {
		t.Fatal(err)
	}
	zb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(zb), int64(len(zb)))
	if err != nil {
		t.Fatalf("zip: %v (%s)", err, zb)
	}
	var zipAll string
	for _, zf := range zr.File {
		rc, _ := zf.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		zipAll += zf.Name + "\n" + string(b)
	}
	noSecrets(t, "zip", zipAll)
	if !strings.Contains(zipAll, "事故対応で非表示") || !strings.Contains(zipAll, "normal.csv") || strings.Contains(zipAll, secretHash) {
		t.Fatalf("zip manifest: %s", zipAll)
	}
	// CSV, package JSON, full JSON.
	for _, p := range []string{
		fmt.Sprintf("/cases/%d/export/answers.csv", id),
		fmt.Sprintf("/cases/%d/export/package.json", id),
		"/export/all.json",
	} {
		_, body = get(t, f.cl["a"], f.base+p)
		noSecrets(t, p, body)
		if strings.Contains(body, secretHash) || strings.Contains(body, secretStorage) {
			t.Errorf("%s leaks hash/storage", p)
		}
		if !strings.Contains(body, "personal_data") && !strings.Contains(body, "個人情報の誤掲載") {
			t.Errorf("%s has no tombstone", p)
		}
	}
	// Notifications and search never held the content.
	_, body = get(t, f.cl["a"], f.base+"/notifications")
	noSecrets(t, "notifications", body)
	// (The query itself is echoed in the search box; the point is
	// that no case matches hidden content.)
	_, body = get(t, f.cl["a"], f.base+"/cases?q=SECRETNAME")
	if strings.Contains(body, "SECRETTITLE") {
		t.Fatal("search matches hidden content")
	}
	// A resubmission does not carry the hidden file back.
	code, body = f.upload(t, "b", path, nil, []excFile{{"files", "fixed.csv", "clean\n"}})
	want(t, "v3", code, 200, body)
	noSecrets(t, "v3 receipt", body)
	subs, _ = f.store.ListSubmissionsForRecipient(rec["b"].ID)
	for _, file := range subs[len(subs)-1].Files {
		if file.IsHidden() {
			t.Fatal("hidden file carried into v3")
		}
	}

	// Attachment restore: uploader only (or involved admin).
	code, body = f.upload(t, "a", fmt.Sprintf("/cases/%d/attachments", id), nil, []excFile{{"file", "様式.txt", "form"}})
	want(t, "attachment", code, 200, body)
	atts, _ := f.store.ListAttachments(id)
	att := atts[0]
	f.post(t, "a", fmt.Sprintf("/cases/%d/attachments/%d/delete", id, att.ID), nil)
	if code, _ := get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/attachments/%d/download", f.base, id, att.ID)); code != 404 {
		t.Fatalf("deleted download %d", code)
	}
	_, body = get(t, f.cl["b"], fmt.Sprintf("%s/cases/%d", f.base, id))
	if strings.Contains(body, "削除済み：") {
		t.Fatal("deleted attachment shown to a non-uploader")
	}
	code, _ = f.post(t, "b", fmt.Sprintf("/cases/%d/attachments/%d/restore", id, att.ID), nil)
	want(t, "non-uploader restore", code, 403, "")
	_, body = get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d", f.base, id))
	if !strings.Contains(body, "削除済み：様式.txt") {
		t.Fatal("uploader sees no restore row")
	}
	code, body = f.post(t, "a", fmt.Sprintf("/cases/%d/attachments/%d/restore", id, att.ID), nil)
	want(t, "restore", code, 200, body)
	if code, body := get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d/attachments/%d/download", f.base, id, att.ID)); code != 200 || !strings.Contains(body, "form") {
		t.Fatalf("restored download %d %s", code, body)
	}
	logs, _ := f.store.ListAuditForCase(id)
	found := false
	for _, e := range logs {
		found = found || e.Action == "attachment.restore"
	}
	if !found {
		t.Fatal("no restore audit")
	}

	// Orphaned case: listed by UID without its title, moved by the
	// administrator, then readable by the new unit.
	empty, err := f.store.CreateOrganizationFull(model.Organization{Name: "廃止予定課", Code: "gone", Kind: "internal", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal, Title: "孤立SECRETTITLE",
		SenderOrgID: empty, OwnerOrgID: empty, Status: model.CaseSent, Deadline: "2027-01-31",
		ResponseMethod: model.ResponseFile, RecipientOrg: []int64{f.org["b"]}})
	if err != nil {
		t.Fatal(err)
	}
	_, body = get(t, f.cl["admin"], f.base+"/admin/accidents")
	if strings.Contains(body, "SECRETTITLE") || !strings.Contains(body, fmt.Sprintf("SHK-%06d", orphan)) || !strings.Contains(body, "廃止予定課") {
		t.Fatalf("orphan list: %s", body)
	}
	code, _ = f.post(t, "a", fmt.Sprintf("/admin/accidents/orphaned/%d/reassign", orphan),
		url.Values{"target_user_id": {itoa(f.user["a"])}})
	want(t, "staff reassign", code, 403, "")
	code, body = f.post(t, "admin", fmt.Sprintf("/admin/accidents/orphaned/%d/reassign", orphan),
		url.Values{"target_user_id": {itoa(f.user["a"])}})
	want(t, "reassign", code, 200, body)
	if !strings.Contains(body, "移管しました") {
		t.Fatalf("reassign result: %s", body)
	}
	if code, _ := get(t, f.cl["a"], fmt.Sprintf("%s/cases/%d", f.base, orphan)); code != 200 {
		t.Fatalf("new unit cannot open the case: %d", code)
	}
	// The administrator still cannot open it: no general case access.
	if code, _ := get(t, f.cl["admin"], fmt.Sprintf("%s/cases/%d", f.base, orphan)); code != 404 {
		t.Fatalf("admin case access %d", code)
	}
}
