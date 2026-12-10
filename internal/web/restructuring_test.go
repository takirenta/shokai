package web

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"shokai/internal/model"
	"shokai/internal/store"
)

var fingerprintRe = regexp.MustCompile(`name="fingerprint" value="([0-9a-f]+)"`)

func TestRestructuringScreenPrivacyAndConfirmation(t *testing.T) {
	f := newExcFixture(t)
	_, _ = f.store.DB().Exec(`UPDATE users SET role='admin' WHERE id=?`, f.user["w"])
	id, rec := f.caseTo(t, "管理者に見せない件名", "b")
	_ = f.store.AssignRecipientUser(rec["b"].ID, f.user["b"])
	_, _ = f.store.AddWatcher(id, f.user["b"], f.user["a"])
	path := fmt.Sprintf("/admin/orgs/%d/restructure", f.org["b"])

	if code, _ := get(t, f.cl["a"], f.base+path); code != 403 {
		t.Fatalf("non-admin restructure %d", code)
	}
	// The edit form cannot deactivate around the preview.
	_, body := f.post(t, "w", fmt.Sprintf("/admin/orgs/%d", f.org["b"]), url.Values{
		"kind": {"internal"}, "name": {"廃棄物対策課"}, "code": {"b"}, "parent_id": {"0"}, "sort_order": {"0"}})
	if !strings.Contains(body, "組織改編・廃止") {
		t.Fatalf("edit deactivation not refused: %s", body)
	}
	if o, _ := f.store.GetOrganization(f.org["b"]); !o.Active {
		t.Fatal("edit form deactivated")
	}

	q := url.Values{"preview": {"1"}, "successor_id": {fmt.Sprint(f.org["d"])},
		"transfer_users": {"1"}, "transfer_recipients": {"1"}, "watcher_action": {"keep"}, "child_mode": {"keep"}}
	code, body := get(t, f.cl["w"], f.base+path+"?"+q.Encode())
	if code != 200 || strings.Contains(body, "管理者に見せない件名") || !strings.Contains(body, "未完了の担当先") {
		t.Fatalf("preview %d %s", code, body)
	}
	fp := fingerprintRe.FindStringSubmatch(body)
	if fp == nil {
		t.Fatalf("no fingerprint: %s", body)
	}
	form := url.Values{"successor_id": {fmt.Sprint(f.org["d"])}, "transfer_users": {"1"},
		"transfer_recipients": {"1"}, "watcher_action": {"keep"}, "child_mode": {"keep"},
		"fingerprint": {fp[1]}}
	_, _ = f.post(t, "w", path, form)
	if o, _ := f.store.GetOrganization(f.org["b"]); !o.Active {
		t.Fatal("unconfirmed restructuring applied")
	}
	form.Set("confirm", "1")
	code, body = f.post(t, "w", path, form)
	if code != 200 {
		t.Fatalf("apply %d %s", code, body)
	}
	if o, _ := f.store.GetOrganization(f.org["b"]); o.Active || o.SuccessorOrgID != f.org["d"] {
		t.Fatalf("unit %+v", o)
	}
	if r, _ := f.store.GetRecipient(rec["b"].ID); r.OrgID != f.org["d"] || r.AssignedUserID != f.user["b"] {
		t.Fatalf("row %+v", r)
	}

	// Former names show in admin and travel in the JSON export.
	o, _ := f.store.GetOrganization(f.org["c"])
	o.Name = "人事政策課"
	_ = f.store.UpdateOrganizationFullBy(f.user["w"], o)
	_, body = get(t, f.cl["w"], f.base+"/admin/orgs")
	if !strings.Contains(body, "旧名：人事課") || !strings.Contains(body, "後継：総務課") {
		t.Fatalf("admin list: %s", body)
	}
	_, _ = f.caseTo(t, "輸出用", "c")
	_, body = get(t, f.cl["a"], f.base+"/export/all.json")
	if !strings.Contains(body, `"former_names"`) || !strings.Contains(body, "人事課") ||
		!strings.Contains(body, `"successor_org_id"`) {
		t.Fatalf("export: %s", body)
	}
}

func TestNextEditionScreenChoices(t *testing.T) {
	f := newExcFixture(t)
	id, rec := f.caseTo(t, "令和8年度調査", "b", "c")
	p := f.store.AttachmentFilePath(id, "form1")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte("form"), 0o644)
	att, _ := f.store.CreateAttachment(model.Attachment{CaseID: id, FileName: "様式.csv",
		StorageName: "form1", Size: 4, Kind: model.AttachmentTemplate, TemplateState: model.TemplateCurrent})
	_, _ = f.store.AddWatcher(id, f.user["w"], f.user["a"])
	// C is abolished into D after the previous edition.
	if _, err := f.store.ApplyRestructuring(f.user["a"], f.org["c"],
		store.RestructuringOptions{SuccessorID: f.org["d"]}); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/cases/%d/next-edition", id)
	if code, _ := get(t, f.cl["b"], f.base+path); code != 404 {
		t.Fatalf("recipient next edition %d", code)
	}
	code, body := get(t, f.cl["a"], f.base+path)
	if code != 200 || !strings.Contains(body, "後継部署「総務課」へ替える") ||
		!strings.Contains(body, "様式.csv") || !strings.Contains(body, "廃止・無効になっています") {
		t.Fatalf("preview %d %s", code, body)
	}
	fp := fingerprintRe.FindStringSubmatch(body)[1]
	form := url.Values{"fingerprint": {fp}, "owner_user_id": {fmt.Sprint(f.user["a"])},
		fmt.Sprintf("recipient_%d", rec["b"].ID): {"keep"},
		fmt.Sprintf("recipient_%d", rec["c"].ID): {"successor"},
		"template_id":                            {fmt.Sprint(att)},
		"watcher_user_id":                        {fmt.Sprint(f.user["w"])}}
	_, _ = f.post(t, "a", path, form)
	if _, err := f.store.PlanNextEdition(id, f.user["a"]); err != nil {
		t.Fatalf("unconfirmed next edition created: %v", err)
	}
	form.Set("confirm", "1")
	code, body = f.post(t, "a", path, form)
	if code != 200 || !strings.Contains(body, "令和9年度調査") {
		t.Fatalf("create %d %s", code, body)
	}
	cases, _ := f.store.ListCases("", f.org["a"], f.user["a"])
	var next int64
	for _, c := range cases {
		if c.PreviousCaseID == id {
			next = c.ID
		}
	}
	if next == 0 {
		t.Fatal("next edition missing")
	}
	if nr, _ := f.store.ListRecipients(next); len(nr) != 2 || nr[1].OrgID != f.org["d"] {
		t.Fatalf("recipients %+v", nr)
	}
	if atts, _ := f.store.ListAttachments(next); len(atts) != 1 || atts[0].StorageName == "form1" {
		t.Fatalf("templates %+v", atts)
	}
	if w, _ := f.store.ListWatchers(next); len(w) != 1 {
		t.Fatalf("watchers %+v", w)
	}
}
