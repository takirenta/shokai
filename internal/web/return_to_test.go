package web

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"

	"shokai/internal/auth"
	"shokai/internal/model"
)

func TestSafeReturnTo(t *testing.T) {
	good := map[string]string{
		"/cases/12":                      "/cases/12",
		"/cases/12/recipients/34/answer": "/cases/12/recipients/34/answer",
		"/cases/12/edit":                 "/cases/12/edit",
		"/cases/12/aggregate":            "/cases/12/aggregate",
		"/cases?deadline=overdue":        "/cases?deadline=overdue",
		"/cases?q=%E8%AA%BF%E6%9F%BB%20%E7%B5%90%E6%9E%9C": "/cases?q=%E8%AA%BF%E6%9F%BB%20%E7%B5%90%E6%9E%9C",
		"/board?kind=external_incoming":                    "/board?kind=external_incoming",
		"/dashboard":                                       "/dashboard",
		"/notifications":                                   "/notifications",
		"/admin/users/3/edit":                              "/admin/users/3/edit",
		"/cases/1/export/submissions.zip":                  "/cases/1/export/submissions.zip",
		"/cases/12#comments":                               "/cases/12", // fragment dropped
	}
	for raw, want := range good {
		if got := safeReturnTo(raw); got != want {
			t.Errorf("safeReturnTo(%q) = %q, want %q", raw, got, want)
		}
	}
	bad := []string{
		"", "cases/12", "https://evil.example/cases/12", "http://evil.example",
		"//evil.example/cases/12", "///evil.example", "/%2f%2fevil.example",
		"/%2Fevil.example", `\evil.example`, `/\evil.example`, "/cases\\12",
		"/cases/%5c..%5cadmin", "javascript:alert(1)", "data:text/html,x",
		"/login", "/login?next=/cases/1", "/logout", "/password", "/healthz",
		"/cases/12/status", "/cases/12/comments", "/cases/12/duplicate",
		"/cases/12/recipients/3/remind", "/notifications/read-all",
		"/admin/users/3/disable", "/dev/switch-user", "/filters",
		"/cases/abc", "/cases/12/", "/cases//12", "/cases/%2e%2e/admin/users",
		"/cases/12%0d%0aSet-Cookie:x", "/cases/12\r\n", "/cases/12\x00",
		"/cases?q=%0d%0a", "/cases/12 x", "/unknown", "/" + strings.Repeat("a", 3000),
		"/cases/%zz", "////evil.example%2f..",
	}
	for _, raw := range bad {
		if got := safeReturnTo(raw); got != "" {
			t.Errorf("safeReturnTo(%q) = %q, want rejected", raw, got)
		}
	}
}

// noRedirectClient keeps cookies but reports redirects instead of
// following them, so the test can read each Location.
func noRedirectClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func doNoRedirect(t *testing.T, client *http.Client, method, target string, form url.Values) (int, string, string) {
	t.Helper()
	var resp *http.Response
	var err error
	if method == http.MethodPost {
		resp, err = client.PostForm(target, form)
	} else {
		resp, err = client.Get(target)
	}
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Location"), string(body)
}

func csrfFrom(t *testing.T, body string) string {
	t.Helper()
	m := csrfFieldRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("page has no csrf_token field")
	}
	return m[1]
}

// loginWithNext posts the real login form carrying next and returns
// the redirect Location.
func loginWithNext(t *testing.T, f webFixture, client *http.Client, email, next string) string {
	t.Helper()
	_, _, body := doNoRedirect(t, client, http.MethodGet, f.base+"/login", nil)
	status, loc, _ := doNoRedirect(t, client, http.MethodPost, f.base+"/login", url.Values{
		"login_id": {email}, "password": {testPassword},
		"csrf_token": {csrfFrom(t, body)}, "next": {next},
	})
	if status != http.StatusSeeOther {
		t.Fatalf("POST /login status = %d, want 303", status)
	}
	return loc
}

func TestLoginReturnToCaseLink(t *testing.T) {
	f := newWebFixture(t)
	recs, err := f.store.ListRecipients(f.visibleCaseID)
	if err != nil || len(recs) != 1 {
		t.Fatalf("recipients: %v %v", recs, err)
	}
	answer := "/cases/" + itoa(f.visibleCaseID) + "/recipients/" + itoa(recs[0].ID) + "/answer"

	client := noRedirectClient(t)
	status, loc, _ := doNoRedirect(t, client, http.MethodGet, f.base+answer, nil)
	if status != http.StatusSeeOther || loc != "/login?next="+url.QueryEscape(answer) {
		t.Fatalf("unauthenticated answer link = %d %q", status, loc)
	}
	_, _, body := doNoRedirect(t, client, http.MethodGet, f.base+loc, nil)
	if !strings.Contains(body, `name="next" value="`+answer+`"`) {
		t.Fatal("login form does not carry the return-to")
	}
	status, loc, _ = doNoRedirect(t, client, http.MethodPost, f.base+"/login", url.Values{
		"login_id": {f.responderEmail}, "password": {testPassword},
		"csrf_token": {csrfFrom(t, body)}, "next": {answer},
	})
	if status != http.StatusSeeOther || loc != answer {
		t.Fatalf("login landed on %d %q, want the answer page", status, loc)
	}

	// Query strings survive; a POST-only or foreign target does not.
	client = noRedirectClient(t)
	_, loc, _ = doNoRedirect(t, client, http.MethodGet, f.base+"/cases?deadline=overdue", nil)
	if loc != "/login?next="+url.QueryEscape("/cases?deadline=overdue") {
		t.Errorf("filtered list return-to = %q", loc)
	}
	_, loc, _ = doNoRedirect(t, noRedirectClient(t), http.MethodPost,
		f.base+"/cases/"+itoa(f.visibleCaseID)+"/status", url.Values{"status": {"closed"}})
	if loc != "/login" {
		t.Errorf("unauthenticated POST Location = %q, want plain /login", loc)
	}
	for _, evil := range []string{"//evil.example/x", "https://evil.example", "/logout", `/\evil.example`} {
		if loc := loginWithNext(t, f, noRedirectClient(t), f.responderEmail, evil); loc != "/dashboard" {
			t.Errorf("login next=%q landed on %q, want /dashboard", evil, loc)
		}
	}
	// A failed login keeps the return-to for the retry.
	client = noRedirectClient(t)
	_, _, body = doNoRedirect(t, client, http.MethodGet, f.base+"/login?next="+url.QueryEscape(answer), nil)
	status, _, body = doNoRedirect(t, client, http.MethodPost, f.base+"/login", url.Values{
		"login_id": {f.responderEmail}, "password": {"wrong-password"},
		"csrf_token": {csrfFrom(t, body)}, "next": {answer},
	})
	if status != http.StatusUnauthorized || !strings.Contains(body, `name="next" value="`+answer+`"`) {
		t.Errorf("failed login = %d, return-to kept: %v", status, strings.Contains(body, answer))
	}
}

func TestLoginReturnToThroughForcedPasswordChange(t *testing.T) {
	f := newWebFixture(t)
	admin, err := f.store.GetUserByLoginID(f.adminEmail)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := auth.HashPassword(testPassword)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CreateUser(admin.OrgID, "初期パスワード", "fresh@a.example.jp", model.RoleStaff, hash, true); err != nil {
		t.Fatal(err)
	}
	target := "/cases/" + itoa(f.visibleCaseID)
	client := noRedirectClient(t)
	if loc := loginWithNext(t, f, client, "fresh@a.example.jp", target); loc != "/password?next="+url.QueryEscape(target) {
		t.Fatalf("forced change redirect = %q", loc)
	}
	_, _, body := doNoRedirect(t, client, http.MethodGet, f.base+"/password?next="+url.QueryEscape(target), nil)
	if !strings.Contains(body, `name="next" value="`+target+`"`) {
		t.Fatal("password form does not carry the return-to")
	}
	status, loc, _ := doNoRedirect(t, client, http.MethodPost, f.base+"/password", url.Values{
		"csrf_token": {csrfFrom(t, body)}, "next": {target},
		"current_password": {testPassword},
		"new_password":     {"a-brand-new-password"}, "new_password_confirm": {"a-brand-new-password"},
	})
	if status != http.StatusSeeOther || loc != target {
		t.Fatalf("after password change = %d %q, want the case", status, loc)
	}
}
