package web

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
)

// Deployment configuration, body limits, headers and logging
// (deployment.go, middleware.go). Requests run through the real
// handler; the body limits are shrunk on the Server so a 413 does
// not cost 200 MB of test memory.

func TestParseDeployment(t *testing.T) {
	for _, c := range []struct {
		raw, want string
		secure    bool
	}{
		{"", "", false},
		{"", "", true}, // TLS proxy, no public URL stated
		{"https://shokai.example.jp", "https://shokai.example.jp", false},
		{"https://shokai.example.jp/", "https://shokai.example.jp", false},
		{"https://shokai.example.jp:8443", "https://shokai.example.jp:8443", true},
		{"http://192.168.1.10:8080", "http://192.168.1.10:8080", false},
		{"http://[::1]:8080", "http://[::1]:8080", false},
		{"  https://shokai.example.jp  ", "https://shokai.example.jp", false},
	} {
		d, err := ParseDeployment(c.raw, c.secure)
		if err != nil || d.PublicURL != c.want || d.SecureCookies != c.secure {
			t.Errorf("ParseDeployment(%q, %v) = %+v, %v; want %q", c.raw, c.secure, d, err, c.want)
		}
	}
	for _, raw := range []string{
		"shokai.example.jp",                   // no scheme
		"ftp://shokai.example.jp",             // wrong scheme
		"https://",                            // no host
		"https://shokai.example.jp/shokai",    // path prefix: routes assume root
		"https://shokai.example.jp/?x=1",      // query
		"https://shokai.example.jp/#top",      // fragment
		"https://user:pass@shokai.example.jp", // credentials
		"https://shokai.example.jp:99999",     // port out of range
		"https://shokai example.jp",           // space in host
		"://nonsense",                         // unparseable
	} {
		if _, err := ParseDeployment(raw, false); err == nil {
			t.Errorf("ParseDeployment(%q) succeeded, want error", raw)
		}
	}
	// Secure cookies under a plain-http public URL make login
	// silently impossible; that is a startup error.
	if _, err := ParseDeployment("http://shokai.example.jp", true); err == nil {
		t.Error("secure cookies + http public URL succeeded, want error")
	}
}

func TestDeploymentWarnings(t *testing.T) {
	https, _ := ParseDeployment("https://shokai.example.jp", false)
	plain, _ := ParseDeployment("http://shokai.example.jp", false)
	forced, _ := ParseDeployment("", true)
	for _, c := range []struct {
		d    Deployment
		addr string
		want int
	}{
		{Deployment{}, ":8080", 1},        // all interfaces, plain, unstated
		{Deployment{}, "0.0.0.0:8080", 1}, //
		{Deployment{}, "192.168.1.10:8080", 1},
		{Deployment{}, "127.0.0.1:8080", 0}, // loopback only
		{Deployment{}, "localhost:8080", 0}, //
		{Deployment{}, "[::1]:8080", 0},     //
		{plain, "127.0.0.1:8080", 1},        // stated http warns anywhere
		{https, "127.0.0.1:8080", 0},        // the intended proxy shape
		{https, ":8080", 1},                 // direct plain access still open
		{forced, ":8080", 0},                // operator stated TLS in front
	} {
		if got := c.d.Warnings(c.addr); len(got) != c.want {
			t.Errorf("Warnings(%+v, %q) = %v, want %d", c.d, c.addr, got, c.want)
		}
	}
}

type deployFixture struct {
	srv    *Server
	store  *store.Store
	dir    string
	log    *bytes.Buffer
	orgA   int64
	orgB   int64
	userID int64
}

func newDeployFixture(t *testing.T, d Deployment) deployFixture {
	t.Helper()
	t.Setenv("SHOKAI_DEV_AUTH", "")
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	hash, _ := auth.HashPassword(testPassword)
	orgA, _ := st.CreateOrganization("本社", "a")
	orgB, _ := st.CreateOrganization("支社", "b")
	userID, err := st.CreateUser(orgA, "管理者", "admin@a.example.jp", model.RoleAdmin, hash, false)
	if err != nil {
		t.Fatal(err)
	}
	buf := &bytes.Buffer{}
	d.LogWriter = buf
	srv, err := NewWithDeployment(st, d)
	if err != nil {
		t.Fatal(err)
	}
	return deployFixture{srv: srv, store: st, dir: dir, log: buf, orgA: orgA, orgB: orgB, userID: userID}
}

func (f deployFixture) do(r *http.Request) *httptest.ResponseRecorder {
	r.RemoteAddr = "10.0.0.9:4321"
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, r)
	return rec
}

func (f deployFixture) logLines(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(f.log.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %q (%v)", line, err)
		}
		out = append(out, m)
	}
	return out
}

func cookieNamed(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// The public URL wins over Host and every forwarded header; without
// one, the request as received is used and forwarded headers are
// still ignored.
func TestCaseURLPublicAndForwardedDistrust(t *testing.T) {
	r := httptest.NewRequest("GET", "http://internal-host:8080/cases/7", nil)
	r.Header.Set("X-Forwarded-Host", "evil.example")
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("X-Forwarded-For", "1.2.3.4")

	d, _ := ParseDeployment("https://shokai.example.jp", false)
	f := newDeployFixture(t, d)
	if got := f.srv.caseURL(r, 7); got != "https://shokai.example.jp/cases/7" {
		t.Errorf("public caseURL = %q", got)
	}
	texts := buildHandoffTexts(model.Case{ID: 7, Title: "照会", Kind: model.CaseKindInternal, Status: model.CaseSent},
		[]model.Recipient{{OrgName: "支社", OrgKind: model.OrgKindInternal, Status: model.RecipientSent}}, f.srv.caseURL(r, 7))
	if !strings.Contains(texts.Announcement, "案件ページ：https://shokai.example.jp/cases/7") ||
		!strings.Contains(texts.Reminder, "https://shokai.example.jp/cases/7") ||
		strings.Contains(texts.Announcement+texts.Reminder, "evil") {
		t.Errorf("handoff texts do not carry the public URL only:\n%s\n---\n%s", texts.Announcement, texts.Reminder)
	}

	bare := newDeployFixture(t, Deployment{})
	if got := bare.srv.caseURL(r, 7); got != "http://internal-host:8080/cases/7" {
		t.Errorf("unstated caseURL = %q, want the request's own host and scheme", got)
	}
}

func loginRequest() *http.Request {
	form := url.Values{"login_id": {"admin@a.example.jp"}, "password": {testPassword}, "csrf_token": {"known-token"}}
	r := httptest.NewRequest("POST", "/login", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(&http.Cookie{Name: loginCSRFCookie, Value: "known-token"})
	return r
}

func TestSecureCookiesAndHSTS(t *testing.T) {
	// Public HTTPS: login CSRF and session cookies are Secure and
	// HSTS is sent, whatever the forwarded headers claim.
	d, _ := ParseDeployment("https://shokai.example.jp", false)
	f := newDeployFixture(t, d)
	r := httptest.NewRequest("GET", "/login", nil)
	r.Header.Set("X-Forwarded-Proto", "http")
	rec := f.do(r)
	if c := cookieNamed(rec, loginCSRFCookie); c == nil || !c.Secure {
		t.Errorf("login CSRF cookie = %+v, want Secure", c)
	}
	if rec.Header().Get("Strict-Transport-Security") != "max-age=31536000" {
		t.Errorf("HSTS = %q", rec.Header().Get("Strict-Transport-Security"))
	}
	rec = f.do(loginRequest())
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login = %d: %s", rec.Code, rec.Body)
	}
	if c := cookieNamed(rec, sessionCookieName); c == nil || !c.Secure || !c.HttpOnly {
		t.Errorf("session cookie = %+v, want Secure+HttpOnly", c)
	}

	// The dev switcher's cookies follow the same rule.
	f.srv.devAuth = true
	rec = f.do(httptest.NewRequest("GET", "/dashboard", nil))
	if c := cookieNamed(rec, devCSRFCookie); c == nil || !c.Secure {
		t.Errorf("dev CSRF cookie = %+v, want Secure", c)
	}
	f.srv.devAuth = false

	// -secure-cookies alone forces Secure without HSTS (no stated
	// public origin to pin).
	forced := newDeployFixture(t, Deployment{SecureCookies: true})
	rec = forced.do(loginRequest())
	if c := cookieNamed(rec, sessionCookieName); c == nil || !c.Secure {
		t.Errorf("forced session cookie = %+v, want Secure", c)
	}
	if rec.Header().Get("Strict-Transport-Security") != "" {
		t.Error("HSTS sent without a public HTTPS origin")
	}

	// Nothing stated, plain connection: a spoofed
	// X-Forwarded-Proto changes nothing.
	bare := newDeployFixture(t, Deployment{})
	r = loginRequest()
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	rec = bare.do(r)
	if c := cookieNamed(rec, sessionCookieName); c == nil || c.Secure {
		t.Errorf("bare session cookie = %+v, want not Secure", c)
	}
	if rec.Header().Get("Strict-Transport-Security") != "" {
		t.Error("HSTS sent on a plain unstated deployment")
	}
	lines := bare.logLines(t)
	if got := lines[len(lines)-1]["remote_ip"]; got != "10.0.0.9" {
		t.Errorf("logged remote_ip = %v, want RemoteAddr, not X-Forwarded-For", got)
	}
}

func TestSecurityHeadersAndRequestID(t *testing.T) {
	f := newDeployFixture(t, Deployment{})
	for _, path := range []string{"/healthz", "/login", "/cases"} { // public, login, redirect
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("X-Request-ID", "caller-chosen")
		rec := f.do(r)
		h := rec.Header()
		for name, want := range map[string]string{
			"X-Content-Type-Options": "nosniff",
			"X-Frame-Options":        "DENY",
			"Referrer-Policy":        "same-origin",
			"Cache-Control":          "no-store",
		} {
			if h.Get(name) != want {
				t.Errorf("%s %s = %q, want %q", path, name, h.Get(name), want)
			}
		}
		csp := h.Get("Content-Security-Policy")
		for _, part := range []string{"default-src 'self'", "script-src 'self' 'unsafe-inline'",
			"style-src 'self' 'unsafe-inline'", "object-src 'none'", "base-uri 'self'",
			"frame-ancestors 'none'", "form-action 'self'"} {
			if !strings.Contains(csp, part) {
				t.Errorf("%s CSP %q lacks %q", path, csp, part)
			}
		}
		if h.Get("Permissions-Policy") == "" {
			t.Errorf("%s has no Permissions-Policy", path)
		}
		if id := h.Get("X-Request-ID"); id == "" || id == "caller-chosen" {
			t.Errorf("%s X-Request-ID = %q, want server-generated", path, id)
		}
	}
	// A download keeps its own type and disposition under the
	// shared headers.
	rec := httptest.NewRecorder()
	f.srv.observe(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", `attachment; filename="x.pdf"`)
		_, _ = io.WriteString(w, "bytes")
	})).ServeHTTP(rec, httptest.NewRequest("GET", "/cases/1/attachments/2/download", nil))
	if rec.Header().Get("Content-Type") != "application/pdf" ||
		!strings.Contains(rec.Header().Get("Content-Disposition"), "attachment") ||
		rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("download headers = %v", rec.Header())
	}
}

func TestAccessLogRedaction(t *testing.T) {
	f := newDeployFixture(t, Deployment{})
	// A failed login carrying every kind of secret, plus a search
	// term in the query.
	form := url.Values{"login_id": {"admin@a.example.jp"}, "password": {"wrong-secret-password"}, "csrf_token": {"known-token"}}
	r := httptest.NewRequest("POST", "/login?next=/cases%3Fq%3Dsecret-search-term", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Cookie", loginCSRFCookie+"=known-token; other=cookie-secret")
	rec := f.do(r)
	logged := f.log.String()
	for _, secret := range []string{"wrong-secret-password", "secret-search-term", "known-token", "cookie-secret", "admin@a.example.jp"} {
		if strings.Contains(logged, secret) {
			t.Errorf("log carries %q:\n%s", secret, logged)
		}
	}
	lines := f.logLines(t)
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want 1", len(lines))
	}
	line := lines[0]
	if line["event"] != "http_request" || line["method"] != "POST" || line["path"] != "/login" ||
		line["request_id"] != rec.Header().Get("X-Request-ID") || line["remote_ip"] != "10.0.0.9" ||
		line["time"] == nil || line["status"] == nil || line["bytes"] == nil || line["duration_ms"] == nil {
		t.Errorf("access line = %v", line)
	}
	if _, ok := line["user_id"]; ok {
		t.Errorf("anonymous request logged a user: %v", line)
	}

	// An authenticated request names the user ID and nothing else
	// about them.
	f.srv.devAuth = true
	f.do(httptest.NewRequest("GET", "/dashboard", nil))
	lines = f.logLines(t)
	if got := lines[len(lines)-1]["user_id"]; got != float64(f.userID) {
		t.Errorf("user_id = %v, want %d", got, f.userID)
	}
}

func TestPanicRecovery(t *testing.T) {
	f := newDeployFixture(t, Deployment{})
	rec := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/cases", nil)
	r.RemoteAddr = "10.0.0.9:4321"
	f.srv.observe(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("secret-filename.xlsx")
	})).ServeHTTP(rec, r)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), rec.Header().Get("X-Request-ID")) {
		t.Errorf("panic response = %d %q", rec.Code, rec.Body)
	}
	if strings.Contains(f.log.String(), "secret-filename") {
		t.Errorf("panic value leaked into the log:\n%s", f.log)
	}
	lines := f.logLines(t)
	if len(lines) != 2 || lines[0]["event"] != "panic" || lines[0]["request_id"] != rec.Header().Get("X-Request-ID") ||
		lines[1]["status"] != float64(500) {
		t.Errorf("panic log = %v", lines)
	}
}

func TestBodyLimitClassification(t *testing.T) {
	l := defaultBodyLimits()
	if l.multiUpload != 202<<20 || l.singleUpload != 22<<20 || l.form != 2<<20 || l.csvImport != 2<<20+64<<10 {
		t.Fatalf("production limits = %+v", l)
	}
	for path, want := range map[string]int64{
		"/cases":                              l.multiUpload,
		"/cases/3/recipients/4/answer":        l.multiUpload,
		"/cases/3/final-submission":           l.multiUpload,
		"/cases/3/attachments":                l.singleUpload,
		"/admin/users/import/preview":         l.csvImport,
		"/admin/orgs/external/import/preview": l.csvImport,
		"/admin/orgs/import":                  l.csvImport,
		"/cases/3/next-edition":               l.form, // carries no files
		"/cases/3/duplicate":                  l.form,
		"/cases/3/attachments/5/delete":       l.form,
		"/cases/3/comments":                   l.form,
		"/login":                              l.form,
		"/admin/users/import/apply":           l.form,
	} {
		if got, _ := l.bodyLimitFor(path); got != want {
			t.Errorf("bodyLimitFor(%q) = %d, want %d", path, got, want)
		}
	}
}

// devPost builds an authenticated (dev switcher) POST whose CSRF
// token is known, so the limit — not the token — decides.
func devRequest(r *http.Request) *http.Request {
	r.AddCookie(&http.Cookie{Name: devCSRFCookie, Value: "known-token"})
	return r
}

func multipartPost(t *testing.T, path, field, filename string, size int, fields map[string]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("csrf_token", "known-token")
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	if field != "" {
		part, err := mw.CreateFormFile(field, filename)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write(bytes.Repeat([]byte("x"), size))
	}
	_ = mw.Close()
	r := httptest.NewRequest("POST", path, &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return devRequest(r)
}

func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, path)
		}
		return nil
	})
	return out
}

func TestUploadLimitsLeaveNothingBehind(t *testing.T) {
	f := newDeployFixture(t, Deployment{})
	f.srv.devAuth = true
	f.srv.limits = bodyLimits{multiUpload: 8192, singleUpload: 4096, csvImport: 2048, form: 1024, memory: 512}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	// Chunked (no ContentLength to pre-check): the MaxBytesReader
	// error must surface as a clean 413 even though the create
	// handler ignores its own ParseMultipartForm error.
	r := multipartPost(t, "/cases", "template_files", "big.txt", 64<<10,
		map[string]string{"kind": "internal", "title": "大きすぎる案件", "recipient_org_id": strconv.FormatInt(f.orgB, 10)})
	r.ContentLength = -1
	rec := f.do(r)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "何も登録していません") {
		t.Fatalf("chunked oversize create = %d %q", rec.Code, rec.Body)
	}
	// Declared length over the limit, and each other class.
	for name, r := range map[string]*http.Request{
		"declared":   multipartPost(t, "/cases", "template_files", "big.txt", 64<<10, nil),
		"attachment": multipartPost(t, "/cases/1/attachments", "file", "big.txt", 64<<10, nil),
		"answer":     multipartPost(t, "/cases/1/recipients/1/answer", "files", "big.txt", 64<<10, nil),
		"final":      multipartPost(t, "/cases/1/final-submission", "files", "big.txt", 64<<10, nil),
		"csv":        multipartPost(t, "/admin/orgs/import", "file", "units.csv", 64<<10, nil),
	} {
		r.ContentLength = -1 // force the reader, not the pre-check, to decide
		if rec := f.do(r); rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s oversize = %d %q, want 413", name, rec.Code, rec.Body)
		}
	}
	// A plain form over its limit, chunked.
	form := url.Values{"csrf_token": {"known-token"}, "body": {strings.Repeat("あ", 4096)}}
	r = devRequest(httptest.NewRequest("POST", "/cases/1/comments", strings.NewReader(form.Encode())))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ContentLength = -1
	if rec := f.do(r); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize form = %d %q, want 413", rec.Code, rec.Body)
	}

	if cases, err := f.store.ListCases("", f.orgA, f.userID); err != nil || len(cases) != 0 {
		t.Errorf("cases after refusals = %v, %v", cases, err)
	}
	if got := filesUnder(t, filepath.Join(f.dir, "attachments")); len(got) != 0 {
		t.Errorf("orphan attachment files: %v", got)
	}
	if got := filesUnder(t, tmp); len(got) != 0 {
		t.Errorf("multipart temp files left: %v", got)
	}

	// Under the limit the same path still works end to end — CSRF,
	// the handler's own parse call, a file spilled to temp space
	// (memory is 512 bytes here) — and the temp file is removed.
	f.srv.limits.multiUpload = 1 << 20
	r = multipartPost(t, "/cases", "template_files", "form.txt", 4096,
		map[string]string{"kind": "internal", "title": "通常の案件", "deadline": "2027-02-01", "recipient_org_id": strconv.FormatInt(f.orgB, 10)})
	rec = f.do(r)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("normal create = %d %q", rec.Code, rec.Body)
	}
	if got := filesUnder(t, filepath.Join(f.dir, "attachments")); len(got) != 1 {
		t.Errorf("stored files = %v, want the one template", got)
	}
	if got := filesUnder(t, tmp); len(got) != 0 {
		t.Errorf("multipart temp files left after success: %v", got)
	}
}
