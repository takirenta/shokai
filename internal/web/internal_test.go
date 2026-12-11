package web

import (
	"fmt"
	"io"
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

func TestInternalDemoFlows(t *testing.T) {
	t.Setenv("SHOKAI_DEV_AUTH", "")
	st, _ := store.Open(filepath.Join(t.TempDir(), "x.db"))
	defer st.Close()
	if _, err := st.Seed(); err != nil {
		t.Fatal(err)
	}
	srv, _ := New(st)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	login := func(email string) *http.Client {
		jar, _ := cookiejar.New(nil)
		c := &http.Client{Jar: jar}
		_, body := get(t, c, ts.URL+"/login")
		tok := csrfFieldRe.FindStringSubmatch(body)[1]
		resp, err := c.PostForm(ts.URL+"/login", url.Values{"login_id": {email}, "password": {store.SeedPassword}, "csrf_token": {tok}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return c
	}
	post := func(c *http.Client, path string, v url.Values) (int, string) {
		_, body := get(t, c, ts.URL+"/cases")
		// cases page may have no form token for viewer; dashboard/layout logout does
		if m := csrfFieldRe.FindStringSubmatch(body); m != nil {
			v.Set("csrf_token", m[1])
		}
		resp, err := c.PostForm(ts.URL+path, v)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	y := login("yamada@aozora-city.example.com")
	s := login("suzuki@aozora-city.example.com")
	// The seed holds only the two origins. A legacy
	// external-outgoing record is pre-existing data, inserted
	// directly, and must stay visible and finishable.
	ownerOrg, _ := st.GetOrganizationByCode("general-affairs")
	cityOrg, err := st.CreateOrganizationFull(model.Organization{Name: "みどり市", Code: "midori-city", Kind: "external", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	legacyID, err := insertLegacyOutgoingCase(st, store.NewCase{Title: "旧い市町村調査",
		SenderOrgID: ownerOrg.ID, OwnerOrgID: ownerOrg.ID, OwnerUserID: 1,
		Status: model.CaseSent, ResponseMethod: model.ResponseFile, RecipientOrg: []int64{cityOrg}})
	if err != nil {
		t.Fatal(err)
	}
	_, body := get(t, y, ts.URL+"/cases/new?kind=internal")
	if !strings.Contains(body, "総務部／財政課") || strings.Contains(body, "あおぞら県</label>") {
		t.Fatal("internal choices")
	}
	_, body = get(t, y, ts.URL+"/cases/new?kind=external_incoming")
	if !strings.Contains(body, "担当部署（複数選択可）") || !strings.Contains(body, "内部期限") {
		t.Fatal("incoming choices")
	}
	for _, path := range []string{"/dashboard", "/cases", "/board?kind=external_outgoing"} {
		_, body = get(t, y, ts.URL+path)
		if !strings.Contains(body, "旧・外部への発照会（記録）") {
			t.Errorf("%s label", path)
		}
	}
	cases, _ := st.ListCases("", 3, 1) // owner unit/user in seed
	byKind := map[string]model.Case{}
	var draft model.Case
	for _, c := range cases {
		// The form-method external-origin case, of the two seeded.
		if c.Kind != "external_incoming" || c.IsForm() {
			byKind[c.Kind] = c
		}
		if c.Status == "draft" {
			draft = c
		}
	}
	in := byKind["external_incoming"]
	recs, _ := st.ListRecipients(in.ID)
	if len(recs) != 3 {
		t.Fatal("multi-unit incoming")
	}
	var waste model.Recipient
	for _, r := range recs {
		if strings.Contains(r.OrgName, "財政") {
			waste = r
		}
	}
	qs, _ := st.ListQuestions(in.ID)
	post(s, fmt.Sprintf("/cases/%d/recipients/%d/answer", in.ID, waste.ID), url.Values{"action": {"draft"}, fmt.Sprintf("q_%d", qs[1].ID): {"DRAFT-SECRET"}})
	post(s, fmt.Sprintf("/cases/%d/recipients/%d/comments", in.ID, waste.ID), url.Values{"body": {"QA-SECRET"}})
	_, body = get(t, y, fmt.Sprintf("%s/cases/%d/export/package.json", ts.URL, in.ID))
	if strings.Contains(body, "DRAFT-SECRET") || strings.Contains(body, "QA-SECRET") || !strings.Contains(body, `"kind": "external_incoming"`) {
		t.Fatal("export privacy/kind")
	}
	// Auto issue + notification.
	post(y, fmt.Sprintf("/cases/%d/status", draft.ID), url.Values{"status": {"sent"}})
	recs, _ = st.ListRecipients(draft.ID)
	for _, r := range recs {
		if r.Status != "sent" {
			t.Fatal("auto sent")
		}
	}
	_, body = get(t, s, ts.URL+"/notifications")
	if !strings.Contains(body, "組織内ペーパーレス") {
		t.Fatal("internal notification")
	}
	// Legacy proxy: non-owner cannot see, owner entry is labelled/audited.
	ext := model.Case{ID: legacyID}
	if code, _ := get(t, s, fmt.Sprintf("%s/cases/%d", ts.URL, ext.ID)); code != 404 {
		t.Fatalf("proxy visibility %d", code)
	}
	recs, _ = st.ListRecipients(ext.ID)
	var city model.Recipient
	for _, r := range recs {
		if r.OrgName == "みどり市" {
			city = r
		}
	}
	_, body = get(t, y, fmt.Sprintf("%s/cases/%d/recipients/%d/answer", ts.URL, ext.ID, city.ID))
	if !strings.Contains(body, "代理記録") {
		t.Fatal("proxy label")
	}
	post(y, fmt.Sprintf("/cases/%d/recipients/%d/answer", ext.ID, city.ID), url.Values{"link_location": {"https://example.jp/PROXY-VALUE.xlsx"}, "note": {"メール受領"}, "received_at": {"2026-12-10T09:30"}, "received_method": {"mail"}})
	_, body = get(t, y, fmt.Sprintf("%s/cases/%d", ts.URL, ext.ID))
	if !strings.Contains(body, "取りまとめ部署の担当者が「みどり市」から受け取った提出を代理記録") || strings.Contains(body, "宛先別質疑") {
		t.Fatal("proxy audit/no external QA")
	}
	_, body = get(t, y, ts.URL+"/export/all.json")
	if !strings.Contains(body, "PROXY-VALUE") || !strings.Contains(body, `"proxy_entry": true`) || strings.Contains(body, "DRAFT-SECRET") {
		t.Fatal("full export")
	}
	// Viewer read-only and external account rejection.
	hash, _ := auth.HashPassword(store.SeedPassword)
	_, _ = st.CreateUser(3, "閲覧", "viewer@x.jp", model.RoleViewer, hash, false)
	v := login("viewer@x.jp")
	if code, _ := post(v, fmt.Sprintf("/cases/%d/status", ext.ID), url.Values{"status": {"closed"}}); code != 403 {
		t.Fatalf("viewer %d", code)
	}
	moe, _ := st.GetOrganizationByCode("prefecture")
	_, body = post(y, "/admin/users", url.Values{"org_id": {itoa(moe.ID)}, "name": {"外部"}, "email": {"ext@x.jp"}, "role": {"staff"}})
	if !strings.Contains(body, "所属部署を選択") && !strings.Contains(body, "所属組織を選択") {
		t.Fatal("external account accepted")
	}
}
