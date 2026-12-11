package web

import (
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
)

func TestBuildICS(t *testing.T) {
	long := strings.Repeat("長い件名の照会", 20)
	events := []store.CalendarEvent{
		{CaseID: 7, CaseUID: "SHK-000007", Title: "売上,実績;確定\\版\n改行" + long,
			Kind: model.CaseKindInternal, SenderName: "企画係",
			Role: store.CalendarRoleRecipient, Label: "回答期限",
			Date: "2026-12-20", Time: "15:00", OrgID: 2},
		{CaseID: 8, CaseUID: "SHK-000008", Title: "年末の照会",
			Kind: model.CaseKindExternalIncoming, SenderName: "甲省",
			Role: store.CalendarRoleExternal, Label: "外部への提出期限（取りまとめ）",
			Date: "2026-12-31"},
	}
	now := time.Date(2026, 12, 11, 1, 2, 3, 0, time.UTC)
	ics := buildICS(events, now, func(id int64) string {
		if id == 7 {
			return "https://shokai.example.jp/cases/7"
		}
		return "/cases/8" // a relative fallback is not written
	})
	if !strings.HasSuffix(ics, "\r\n") || strings.Contains(strings.ReplaceAll(ics, "\r\n", ""), "\n") {
		t.Fatalf("line endings %q", ics)
	}
	for _, line := range strings.Split(strings.TrimSuffix(ics, "\r\n"), "\r\n") {
		if len(line) > 75 || !utf8.ValidString(line) {
			t.Errorf("physical line %d octets %q", len(line), line)
		}
	}
	unfolded := strings.ReplaceAll(ics, "\r\n ", "")
	for _, want := range []string{
		"UID:shokai-case-7-recipient-2@shokai",
		"UID:shokai-case-8-external@shokai",
		"DTSTAMP:20261211T010203Z",
		// 15:00 Japanese wall time is 06:00 UTC, whatever zone the
		// calendar that opens it is in.
		"DTSTART:20261220T060000Z", "DTEND:20261220T063000Z",
		"DTSTART;VALUE=DATE:20261231", "DTEND;VALUE=DATE:20270101",
		`SUMMARY:[SHK-000007] 売上\,実績\;確定\\版\n改行` + long + "（回答期限）",
		"URL:https://shokai.example.jp/cases/7",
	} {
		if !strings.Contains(unfolded, want) {
			t.Errorf("missing %q:\n%s", want, unfolded)
		}
	}
	if strings.Contains(unfolded, "URL:/cases/8") || strings.Contains(unfolded, "VTIMEZONE") {
		t.Errorf("relative URL or timezone block:\n%s", unfolded)
	}
	// The same work downloaded again keeps its UIDs.
	if again := buildICS(events, now.Add(time.Hour), func(int64) string { return "" }); !strings.Contains(
		again, "UID:shokai-case-7-recipient-2@shokai") {
		t.Error("UID not stable")
	}
}

func loginAs(t *testing.T, f *excFixture, key, org, login, role string) {
	t.Helper()
	hash, _ := auth.HashPassword(testPassword)
	id, err := f.store.CreateUser(f.org[org], key, login, role, hash, false)
	if err != nil {
		t.Fatal(err)
	}
	f.user[key] = id
	jar, _ := cookiejar.New(nil)
	cl := &http.Client{Jar: jar}
	_, body := get(t, cl, f.base+"/login")
	tok := csrfFieldRe.FindStringSubmatch(body)[1]
	resp, err := cl.PostForm(f.base+"/login", url.Values{
		"login_id": {login}, "password": {testPassword}, "csrf_token": {tok}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	f.cl[key] = cl
}

func TestBulkCasesScreensAndCalendarDownload(t *testing.T) {
	f := newExcFixture(t)
	loginAs(t, f, "viewer", "a", "viewer@x.jp", model.RoleViewer)
	if code, _ := get(t, f.cl["viewer"], f.base+"/bulk-cases"); code != http.StatusForbidden {
		t.Errorf("viewer bulk cases %d", code)
	}
	header := store.BulkCaseColumns()
	table := header + "\n" +
		"internal,年次調査,2027-01-20,15:00,,b;c,,,,\n" +
		"external_outgoing,取引先調査,2027-02-01,,,x,,,,\n"
	code, body := f.post(t, "a", "/bulk-cases/preview", url.Values{"table": {table}})
	want(t, "preview", code, 200, body)
	for _, s := range []string{"2行", "年次調査", "廃棄物対策課（b）", "さくら市（x）", "発出も通知もしません"} {
		if !strings.Contains(body, s) {
			t.Errorf("preview missing %s:\n%s", s, body)
		}
	}
	token := importTokenRe.FindStringSubmatch(body)
	if token == nil {
		t.Fatalf("no token:\n%s", body)
	}
	if cases, _ := f.store.ListCases("", f.org["a"], f.user["a"]); len(cases) != 0 {
		t.Fatal("preview wrote")
	}
	// The preview belongs to its user and session.
	_, body = f.post(t, "b", "/bulk-cases/apply", url.Values{"token": {token[1]}})
	if !strings.Contains(body, "すでに使われています") {
		t.Fatalf("other user's token: %s", body)
	}
	code, body = f.post(t, "a", "/bulk-cases/apply", url.Values{"token": {token[1]}})
	want(t, "apply", code, 200, body)
	if !strings.Contains(body, "すべて下書きです") {
		t.Errorf("result:\n%s", body)
	}
	cases, _ := f.store.ListCases("", f.org["a"], f.user["a"])
	if len(cases) != 2 {
		t.Fatalf("drafts %+v", cases)
	}
	// Single-use: the same submit again creates nothing.
	_, body = f.post(t, "a", "/bulk-cases/apply", url.Values{"token": {token[1]}})
	if !strings.Contains(body, "すでに使われています") {
		t.Fatalf("token reuse: %s", body)
	}
	if cases, _ := f.store.ListCases("", f.org["a"], f.user["a"]); len(cases) != 2 {
		t.Fatal("double submit duplicated drafts")
	}
	// Drafts are not calendar work yet.
	_, ics := get(t, f.cl["a"], f.base+"/calendar.ics")
	if strings.Contains(ics, "年次調査") {
		t.Errorf("draft in calendar:\n%s", ics)
	}

	// A live case with private text: the calendar carries the title
	// and the deadline, nothing else.
	id, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal,
		Title: "売上実績", Description: "SECRET-DESC", DocNumber: "SECRET-DOC",
		SenderOrgID: f.org["b"], OwnerOrgID: f.org["b"], OwnerUserID: f.user["b"],
		Status: model.CaseSent, ResponseMethod: model.ResponseFile,
		Deadline: "2027-03-01", DeadlineTime: "09:00", RecipientOrg: []int64{f.org["a"]}})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := f.cl["a"].Get(f.base + "/calendar.ics")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	ics = string(raw)
	if resp.StatusCode != 200 ||
		!strings.HasPrefix(resp.Header.Get("Content-Type"), "text/calendar") ||
		!strings.Contains(resp.Header.Get("Content-Disposition"), "shokai-deadlines.ics") ||
		!strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		t.Errorf("calendar headers %d %v", resp.StatusCode, resp.Header)
	}
	if !strings.Contains(ics, "売上実績") || !strings.Contains(ics, "DTSTART:20270301T000000Z") ||
		!strings.Contains(ics, fmt.Sprintf("/cases/%d", id)) {
		t.Errorf("calendar:\n%s", ics)
	}
	for _, secret := range []string{"SECRET-DESC", "SECRET-DOC"} {
		if strings.Contains(ics, secret) {
			t.Errorf("calendar leaks %s", secret)
		}
	}
	// Another unit's calendar does not carry it as recipient work,
	// and there is no unauthenticated address at all.
	_, ics = get(t, f.cl["d"], f.base+"/calendar.ics")
	if strings.Contains(ics, "売上実績") {
		t.Errorf("invisible case in calendar:\n%s", ics)
	}
	anon := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err = anon.Get(f.base + "/calendar.ics")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther ||
		!strings.HasPrefix(resp.Header.Get("Location"), "/login") {
		t.Errorf("anonymous calendar %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if n, _ := defaultBodyLimits().bodyLimitFor("/bulk-cases/preview"); n != defaultBodyLimits().csvImport {
		t.Errorf("bulk cases body limit %d", n)
	}
}

func TestAdminSetupChecklist(t *testing.T) {
	f := newExcFixture(t)
	accAdmin(t, f) // administrator in w, unrelated to the case below
	if _, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal,
		Title: "SECRET-TITLE", SenderOrgID: f.org["a"], OwnerOrgID: f.org["a"],
		Status: model.CaseSent, ResponseMethod: model.ResponseFile,
		RecipientOrg: []int64{f.org["b"]}}); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, f.cl["a"], f.base+"/admin/setup"); code != http.StatusForbidden {
		t.Errorf("staff setup %d", code)
	}
	code, body := get(t, f.cl["admin"], f.base+"/admin/setup")
	want(t, "setup", code, 200, body)
	for _, s := range []string{
		"有効な組織内部署 6 件", "有効な外部組織 2 件", "管理者が1人です",
		"試しの案件", "バックアップが実行されているかどうかは、この画面では分かりません",
		"shokai backup -to", "shokai check", "戻したことのないバックアップ",
		"自動では入れません", "案件の中身や件数はここでは読んでいません",
	} {
		if !strings.Contains(body, s) {
			t.Errorf("setup missing %s:\n%s", s, body)
		}
	}
	if strings.Contains(body, "SECRET-TITLE") {
		t.Error("setup leaks a case title")
	}
}
