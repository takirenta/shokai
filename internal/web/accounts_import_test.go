package web

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
)

// Account operations end to end: CSV preview/apply through the real
// routes and CSRF, search, last login, login unlock, the
// organization-wide administrator guard, and external contacts.

type acctWeb struct {
	webFixture
	srv             *Server
	a, b, ext       int64
	admin, bAdmin   model.User
	staff, outsider model.User
	hiddenCase      int64
}

func newAcctWeb(t *testing.T) acctWeb {
	t.Helper()
	t.Setenv("SHOKAI_DEV_AUTH", "")
	st, err := store.Open(filepath.Join(t.TempDir(), "accounts-web.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	hash, _ := auth.HashPassword(testPassword)
	f := acctWeb{}
	f.store = st
	mkOrg := func(name, code, kind string) int64 {
		id, err := st.CreateOrganizationFull(model.Organization{Name: name, Code: code, Kind: kind, Active: true})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	f.a = mkOrg("甲課", "a", model.OrgKindInternal)
	f.b = mkOrg("乙課", "b", model.OrgKindInternal)
	f.ext = mkOrg("外部団体", "ext", model.OrgKindExternal)
	mkUser := func(org int64, name, email, role string) model.User {
		id, err := st.CreateUser(org, name, email, role, hash, false)
		if err != nil {
			t.Fatal(err)
		}
		u, _ := st.GetUserAuth(id)
		return u
	}
	f.admin = mkUser(f.a, "甲 管理", "admin@example.jp", model.RoleAdmin)
	f.bAdmin = mkUser(f.b, "乙 管理", "badmin@example.jp", model.RoleAdmin)
	f.staff = mkUser(f.a, "甲 一郎", "staff@example.jp", model.RoleStaff)
	f.outsider = mkUser(f.b, "乙 一郎", "outsider@example.jp", model.RoleStaff)
	f.adminEmail = f.admin.Email
	// 乙課's own case: 甲課's administrator cannot read it.
	f.hiddenCase, err = st.CreateCase(store.NewCase{Kind: model.CaseKindInternal, Title: "SECRET件名",
		SenderOrgID: f.b, OwnerOrgID: f.b, OwnerUserID: f.outsider.ID, Status: model.CaseSent,
		RecipientOrg: []int64{f.b}})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	f.srv = srv
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	f.base = ts.URL
	return f
}

func uploadCSV(t *testing.T, client *http.Client, target, csrf, body string) (int, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("csrf_token", csrf)
	part, _ := mw.CreateFormFile("file", "import.csv")
	_, _ = io.WriteString(part, body)
	mw.Close()
	resp, err := client.Post(target, mw.FormDataContentType(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

var importTokenRe = regexp.MustCompile(`name="token" value="([^"]+)"`)

func importToken(t *testing.T, body string) string {
	t.Helper()
	m := importTokenRe.FindStringSubmatch(body)
	if m == nil || m[1] == "" {
		t.Fatalf("no preview token in:\n%s", body)
	}
	return m[1]
}

func postForm(t *testing.T, client *http.Client, target string, form url.Values) (int, string) {
	t.Helper()
	resp, err := client.PostForm(target, form)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestUserImportWebFlow(t *testing.T) {
	f := newAcctWeb(t)
	if _, err := f.store.AddWatcher(f.hiddenCase, f.staff.ID, f.admin.ID); err != nil {
		t.Fatal(err)
	}
	admin := f.login(t, f.admin.Email)
	staff := f.login(t, f.staff.Email)
	if status, _ := get(t, staff, f.base+"/admin/users/import"); status != http.StatusForbidden {
		t.Errorf("staff import page = %d, want 403", status)
	}
	status, body := get(t, admin, f.base+"/admin/users/import")
	if status != 200 || !strings.Contains(body, "login_id,name,unit_code,role,active") ||
		!strings.Contains(body, "パスワードの列はありません") || !strings.Contains(body, "Shift_JIS") {
		t.Fatalf("upload page %d:\n%s", status, body)
	}
	csrf := csrfFrom(t, body)

	// No CSRF, no preview; an oversized file is refused before parsing.
	csv := "login_id,name,unit_code,role,active\n" +
		"new@example.jp,新人,b,staff,1\n" +
		"staff@example.jp,甲 一郎,b,staff,1\n"
	if status, _ := uploadCSV(t, admin, f.base+"/admin/users/import/preview", "wrong", csv); status != http.StatusForbidden {
		t.Errorf("bad CSRF preview = %d, want 403", status)
	}
	big := csv + strings.Repeat("x@example.jp,甲,a,staff,1\n", 120000)
	if status, _ := uploadCSV(t, admin, f.base+"/admin/users/import/preview", csrf, big); status != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized preview = %d, want 413", status)
	}

	status, body = uploadCSV(t, admin, f.base+"/admin/users/import/preview", csrf, csv)
	if status != 200 || !strings.Contains(body, "新規 1・変更 1") ||
		!strings.Contains(body, "関係者として登録されている案件が 1 件") {
		t.Fatalf("preview %d:\n%s", status, body)
	}
	if strings.Contains(body, "SECRET") {
		t.Error("preview names a case the administrator cannot read")
	}
	if _, err := f.store.GetUserByLoginID("new@example.jp"); err == nil {
		t.Fatal("preview wrote")
	}
	token := importToken(t, body)

	// A forged token, and tampered hidden fields beside a real one,
	// change nothing: the bytes live server-side.
	_, body = postForm(t, admin, f.base+"/admin/users/import/apply", url.Values{
		"csrf_token": {csrf}, "token": {"forged"}, "watcher_3": {"keep"}})
	if !strings.Contains(body, "選び直してください") {
		t.Errorf("forged token:\n%s", body)
	}
	// Missing watcher decision: back to the preview, still unwritten.
	_, body = postForm(t, admin, f.base+"/admin/users/import/apply", url.Values{
		"csrf_token": {csrf}, "token": {token},
		"login_id": {"evil@example.jp"}, "role": {"admin"}})
	if !strings.Contains(body, "すべて選んでください") {
		t.Fatalf("undecided apply:\n%s", body)
	}
	if _, err := f.store.GetUserByLoginID("new@example.jp"); err == nil {
		t.Fatal("undecided apply wrote")
	}
	token = importToken(t, body)

	status, body = postForm(t, admin, f.base+"/admin/users/import/apply", url.Values{
		"csrf_token": {csrf}, "token": {token}, "watcher_3": {"keep"},
		"login_id": {"evil@example.jp"}, "role": {"admin"}})
	if status != 200 || !strings.Contains(body, "初期パスワード（この画面で一度だけ）") ||
		!strings.Contains(body, "new@example.jp") {
		t.Fatalf("result %d:\n%s", status, body)
	}
	if _, err := f.store.GetUserByLoginID("evil@example.jp"); err == nil {
		t.Error("tampered hidden field was honoured")
	}
	created, err := f.store.GetUserByLoginID("new@example.jp")
	if err != nil || !created.MustChangePassword || created.Role != model.RoleStaff {
		t.Errorf("created %+v %v", created, err)
	}
	if w, _ := f.store.ListWatchers(f.hiddenCase); len(w) != 1 {
		t.Error("explicit keep dropped the watcher")
	}
	// The issued password is on the result page and nowhere stored.
	m := regexp.MustCompile(`<code>([^<]+)</code>`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no issued password on the result page")
	}
	var n int
	f.store.DB().QueryRow(`SELECT COUNT(*) FROM audit_log WHERE detail LIKE '%'||?||'%'`, m[1]).Scan(&n)
	if n != 0 {
		t.Error("initial password in the audit log")
	}
	if ok, _ := auth.VerifyPassword(m[1], created.PasswordHash); !ok {
		t.Error("shown password does not verify")
	}
}

func TestAdminSearchLastLoginAndUnlock(t *testing.T) {
	f := newAcctWeb(t)
	admin := f.login(t, f.admin.Email) // a real login stamps last_login_at
	_, body := get(t, admin, f.base+"/admin/users?q="+url.QueryEscape("一郎"))
	if !strings.Contains(body, "甲 一郎") || !strings.Contains(body, "乙 一郎") || strings.Contains(body, "badmin@example.jp") {
		t.Errorf("name search:\n%s", body)
	}
	_, body = get(t, admin, f.base+"/admin/users?q=staff%40example.jp")
	if !strings.Contains(body, "甲 一郎") || strings.Contains(body, "乙 一郎") {
		t.Errorf("login ID search:\n%s", body)
	}
	_, body = get(t, admin, f.base+"/admin/users")
	if u, _ := f.store.GetUserAuth(f.admin.ID); u.LastLoginAt.IsZero() {
		t.Fatal("real login did not stamp last_login_at")
	}
	if !strings.Contains(body, "最終ログイン") || !strings.Contains(body, "記録なし") {
		t.Errorf("last login column:\n%s", body)
	}
	csrf := csrfFrom(t, body)

	// Lock the staff login from two addresses, and another account
	// from one of them.
	for _, key := range []string{"staff@example.jp|192.0.2.1", "staff@example.jp|192.0.2.2", "outsider@example.jp|192.0.2.1"} {
		for i := 0; i < loginMaxFailures; i++ {
			f.srv.limiter.fail(key)
		}
	}
	_, body = get(t, admin, f.base+"/admin/users")
	if !strings.Contains(body, "ログインロック中") || !strings.Contains(body, "ロック解除") {
		t.Fatalf("lock not shown:\n%s", body)
	}
	postForm(t, admin, fmt.Sprintf("%s/admin/users/%d/unlock", f.base, f.staff.ID),
		url.Values{"csrf_token": {csrf}})
	if f.srv.limiter.locked("staff@example.jp|192.0.2.1") || f.srv.limiter.locked("staff@example.jp|192.0.2.2") ||
		f.srv.limiter.lockedUser(f.staff.Email) {
		t.Error("unlock left a limiter key for the user")
	}
	if !f.srv.limiter.locked("outsider@example.jp|192.0.2.1") {
		t.Error("unlock cleared another account")
	}
	// Failures went too: one more mistake does not instantly re-lock.
	f.srv.limiter.fail("staff@example.jp|192.0.2.1")
	if f.srv.limiter.locked("staff@example.jp|192.0.2.1") {
		t.Error("failure count survived the unlock")
	}
}

func TestLastAdminGuardIsOrganizationWide(t *testing.T) {
	f := newAcctWeb(t)
	admin := f.login(t, f.admin.Email)
	_, body := get(t, admin, f.base+"/admin/users")
	csrf := csrfFrom(t, body)

	// 乙課's only administrator may be demoted: 甲課's administrator
	// still administers the whole organization. (The old per-unit
	// guard refused this.)
	status, body := postForm(t, admin, fmt.Sprintf("%s/admin/users/%d", f.base, f.bAdmin.ID), url.Values{
		"csrf_token": {csrf}, "org_id": {fmt.Sprint(f.b)}, "name": {f.bAdmin.Name},
		"email": {f.bAdmin.Email}, "role": {model.RoleStaff}})
	if status != 200 || strings.Contains(body, "最後の管理者") {
		t.Fatalf("demote other unit's admin %d:\n%s", status, body)
	}
	if u, _ := f.store.GetUserAuth(f.bAdmin.ID); u.Role != model.RoleStaff {
		t.Fatalf("demotion lost: %+v", u)
	}
	if n, _ := f.store.CountActiveAdmins(0); n != 1 {
		t.Fatalf("admins = %d", n)
	}
	// Moving the last administrator to another unit is allowed.
	_, body = get(t, admin, fmt.Sprintf("%s/admin/users/%d/edit", f.base, f.admin.ID))
	csrf = csrfFrom(t, body)
	postForm(t, admin, fmt.Sprintf("%s/admin/users/%d", f.base, f.admin.ID), url.Values{
		"csrf_token": {csrf}, "org_id": {fmt.Sprint(f.b)}, "name": {f.admin.Name},
		"email": {f.admin.Email}, "role": {model.RoleAdmin}})
	if u, _ := f.store.GetUserAuth(f.admin.ID); u.OrgID != f.b || u.Role != model.RoleAdmin {
		t.Errorf("last administrator could not move unit: %+v", u)
	}
	// The CSV guard is where the final state can really reach zero
	// (a logged-in administrator always remains in the screens);
	// it is covered in the store tests.
}

func TestExternalImportAndContactsWeb(t *testing.T) {
	f := newAcctWeb(t)
	admin := f.login(t, f.admin.Email)
	status, body := get(t, admin, f.base+"/admin/orgs/external/import")
	if status != 200 || !strings.Contains(body, "contact_department") || !strings.Contains(body, "アカウントは作らず") {
		t.Fatalf("upload page %d:\n%s", status, body)
	}
	csrf := csrfFrom(t, body)
	csv := "code,name,sort_order,active,contact_name,contact_department,contact_email,contact_phone\n" +
		"city,市役所,10,1,市 担当,環境課,city@example.jp,092-000-0000\n" +
		"a,部署を乗っ取る,,,,,,\n"
	_, body = uploadCSV(t, admin, f.base+"/admin/orgs/external/import/preview", csrf, csv)
	if !strings.Contains(body, "エラーがあるため取り込めません") || !strings.Contains(body, "自組織の部署です") {
		t.Fatalf("error preview:\n%s", body)
	}
	if _, err := f.store.GetOrganizationByCode("city"); err == nil {
		t.Fatal("preview wrote")
	}

	csv = "code,name,sort_order,active,contact_name,contact_department,contact_email,contact_phone\n" +
		"city,市役所,10,1,市 担当,環境課,city@example.jp,092-000-0000\n"
	_, body = uploadCSV(t, admin, f.base+"/admin/orgs/external/import/preview", csrf, csv)
	_, body = postForm(t, admin, f.base+"/admin/orgs/external/import/apply", url.Values{
		"csrf_token": {csrf}, "token": {importToken(t, body)}})
	if !strings.Contains(body, "取り込みました") {
		t.Fatalf("result:\n%s", body)
	}
	city, _ := f.store.GetOrganizationByCode("city")
	if city.ContactEmail != "city@example.jp" {
		t.Fatalf("city %+v", city)
	}
	if _, err := f.store.GetUserByLoginID("city@example.jp"); err == nil {
		t.Error("contact got an account")
	}
	// Shown in the master, editable on the form.
	_, body = get(t, admin, f.base+"/admin/orgs")
	if !strings.Contains(body, "環境課／市 担当／city@example.jp／092-000-0000") {
		t.Errorf("contact not listed:\n%s", body)
	}
	_, body = get(t, admin, fmt.Sprintf("%s/admin/orgs/%d/edit", f.base, city.ID))
	if !strings.Contains(body, `name="contact_email" value="city@example.jp"`) {
		t.Fatalf("edit form:\n%s", body)
	}
	postForm(t, admin, fmt.Sprintf("%s/admin/orgs/%d", f.base, city.ID), url.Values{
		"csrf_token": {csrfFrom(t, body)}, "kind": {"external"}, "name": {"市役所"}, "code": {"city"},
		"parent_id": {"0"}, "sort_order": {"10"}, "active": {"1"},
		"contact_department": {"環境課"}, "contact_name": {"市 新担当"},
		"contact_email": {"city2@example.jp"}, "contact_phone": {"092-111-1111"}})
	if city, _ = f.store.GetOrganizationByCode("city"); city.ContactName != "市 新担当" || city.ContactPhone != "092-111-1111" {
		t.Errorf("contact edit lost: %+v", city)
	}
	// An internal unit never carries a contact, whatever is sent.
	_, body = get(t, admin, fmt.Sprintf("%s/admin/orgs/%d/edit", f.base, f.a))
	postForm(t, admin, fmt.Sprintf("%s/admin/orgs/%d", f.base, f.a), url.Values{
		"csrf_token": {csrfFrom(t, body)}, "kind": {"internal"}, "name": {"甲課"}, "code": {"a"},
		"parent_id": {"0"}, "sort_order": {"0"}, "active": {"1"},
		"contact_name": {"紛れ込み"}, "contact_email": {"x@example.jp"}})
	if o, _ := f.store.GetOrganization(f.a); o.ContactName+o.ContactEmail != "" {
		t.Errorf("internal unit carries a contact: %+v", o)
	}
}
