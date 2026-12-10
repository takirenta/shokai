package web

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
)

// These tests exercise the critical authorization gates end to end
// over HTTP: the login wall, U-03 case visibility (an invisible
// case must be a 404, indistinguishable from a nonexistent one),
// and the admin-only user management screens. They run against a
// throwaway database and an httptest server on an ephemeral port.

const testPassword = "test-password-123"

type webFixture struct {
	base           string
	store          *store.Store
	adminEmail     string // org A, 管理者
	responderEmail string // org B, 回答者
	visibleCaseID  int64  // sent by org A to org B
	hiddenCaseID   int64  // sent by org A to org C — org B is not involved
}

func newWebFixture(t *testing.T) webFixture {
	t.Helper()
	// Real authentication must be on for these tests (the DEV ONLY
	// bypass would invalidate them).
	t.Setenv("SHOKAI_DEV_AUTH", "")

	st, err := store.Open(filepath.Join(t.TempDir(), "web-test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	hash, err := auth.HashPassword(testPassword)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	mkOrg := func(name, code string) int64 {
		id, err := st.CreateOrganization(name, code)
		if err != nil {
			t.Fatalf("CreateOrganization(%s): %v", name, err)
		}
		return id
	}
	orgA := mkOrg("県庁", "a")
	orgB := mkOrg("市役所", "b")
	orgC := mkOrg("他団体", "c")

	mkUser := func(orgID int64, name, email, role string) {
		if _, err := st.CreateUser(orgID, name, email, role, hash, false); err != nil {
			t.Fatalf("CreateUser(%s): %v", email, err)
		}
	}
	f := webFixture{store: st, adminEmail: "admin@a.example.jp", responderEmail: "resp@b.example.jp"}
	mkUser(orgA, "管理者", f.adminEmail, model.RoleAdmin)
	mkUser(orgB, "回答者", f.responderEmail, model.RoleResponder)
	mkUser(orgC, "他団体職員", "staff@c.example.jp", model.RoleResponder)

	senderUser, err := st.GetUserByLoginID(f.adminEmail)
	if err != nil {
		t.Fatalf("GetUserByLoginID: %v", err)
	}
	f.visibleCaseID, err = st.CreateCase(store.NewCase{
		Direction:    model.DirectionOutgoing,
		Title:        "B市宛の照会",
		SenderOrgID:  orgA,
		OwnerUserID:  senderUser.ID,
		Status:       model.CaseSent,
		Questions:    []model.Question{{Label: "項目1", Type: model.QuestionText}},
		RecipientOrg: []int64{orgB},
	})
	if err != nil {
		t.Fatalf("CreateCase(visible): %v", err)
	}
	f.hiddenCaseID, err = st.CreateCase(store.NewCase{
		Direction:    model.DirectionOutgoing,
		Title:        "C団体宛の照会",
		SenderOrgID:  orgA,
		OwnerUserID:  senderUser.ID,
		Status:       model.CaseSent,
		Questions:    []model.Question{{Label: "項目1", Type: model.QuestionText}},
		RecipientOrg: []int64{orgC},
	})
	if err != nil {
		t.Fatalf("CreateCase(hidden): %v", err)
	}

	srv, err := New(st)
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	f.base = ts.URL
	return f
}

var csrfFieldRe = regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)

// login performs the real login flow (GET the form for the CSRF
// cookie/token, then POST credentials) and returns a client whose
// cookie jar holds the session.
func (f webFixture) login(t *testing.T, email string) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar: %v", err)
	}
	client := &http.Client{Jar: jar}

	resp, err := client.Get(f.base + "/login")
	if err != nil {
		t.Fatalf("GET /login: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read /login body: %v", err)
	}
	m := csrfFieldRe.FindSubmatch(body)
	if m == nil {
		t.Fatal("login form has no csrf_token field")
	}

	resp, err = client.PostForm(f.base+"/login", url.Values{
		"login_id":   {email},
		"password":   {testPassword},
		"csrf_token": {string(m[1])},
	})
	if err != nil {
		t.Fatalf("POST /login: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /login as %s: status %d, want 200 (dashboard after redirect)", email, resp.StatusCode)
	}
	return client
}

func get(t *testing.T, client *http.Client, url string) (int, string) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s body: %v", url, err)
	}
	return resp.StatusCode, string(body)
}

func TestUnauthenticatedRedirectToLogin(t *testing.T) {
	f := newWebFixture(t)
	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get(f.base + "/cases")
	if err != nil {
		t.Fatalf("GET /cases: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("unauthenticated GET /cases status = %d, want 303", resp.StatusCode)
	}
	// The page asked for rides along as the login return-to
	// (return_to_test.go covers the validation).
	if loc := resp.Header.Get("Location"); loc != "/login?next=%2Fcases" {
		t.Errorf("unauthenticated GET /cases Location = %q, want /login?next=%%2Fcases", loc)
	}
}

func TestInvisibleCaseReturns404(t *testing.T) {
	f := newWebFixture(t)
	client := f.login(t, f.responderEmail)

	// The case addressed to the responder's organization loads.
	status, _ := get(t, client, f.base+"/cases/"+itoa(f.visibleCaseID))
	if status != http.StatusOK {
		t.Errorf("visible case status = %d, want 200", status)
	}

	// A case the responder's organization is not involved in is a
	// 404 — and so is a case that does not exist at all. The two
	// must be indistinguishable.
	status, _ = get(t, client, f.base+"/cases/"+itoa(f.hiddenCaseID))
	if status != http.StatusNotFound {
		t.Errorf("invisible case status = %d, want 404", status)
	}
	status, _ = get(t, client, f.base+"/cases/999999")
	if status != http.StatusNotFound {
		t.Errorf("nonexistent case status = %d, want 404", status)
	}
}

func TestNonAdminBlockedFromAdmin(t *testing.T) {
	f := newWebFixture(t)

	responder := f.login(t, f.responderEmail)
	status, _ := get(t, responder, f.base+"/admin/users")
	if status != http.StatusForbidden {
		t.Errorf("responder GET /admin/users status = %d, want 403", status)
	}

	// Positive control: an administrator gets the page.
	admin := f.login(t, f.adminEmail)
	status, body := get(t, admin, f.base+"/admin/users")
	if status != http.StatusOK {
		t.Errorf("admin GET /admin/users status = %d, want 200", status)
	}
	if !strings.Contains(body, "ユーザー") {
		t.Error("admin user list page does not look like the user list")
	}
}

func itoa(id int64) string { return strconv.FormatInt(id, 10) }
