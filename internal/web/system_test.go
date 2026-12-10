package web

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"shokai/internal/store"
	"shokai/internal/version"
)

func TestAdminSystemScreen(t *testing.T) {
	f := newWebFixture(t)
	admin := f.login(t, f.adminEmail)
	status, body := get(t, admin, f.base+"/admin/system")
	if status != http.StatusOK {
		t.Fatalf("GET /admin/system: %d", status)
	}
	for _, want := range []string{
		version.String(), "マイグレーション", "容量", "ディスク",
		"管理者", f.adminEmail, "shokai check", "shokai backup",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("system screen lacks %q", want)
		}
	}
	// The responder is not an administrator and does not get the
	// server's paths or version.
	resp := f.login(t, f.responderEmail)
	if status, _ := get(t, resp, f.base+"/admin/system"); status == http.StatusOK {
		t.Error("non-admin read the system screen")
	}
}

func TestHealthz(t *testing.T) {
	f := newWebFixture(t)
	status, body := get(t, http.DefaultClient, f.base+"/healthz")
	if status != http.StatusOK || strings.TrimSpace(body) != "ok" {
		t.Fatalf("healthz: %d %q", status, body)
	}
	// A database that cannot answer is ng with no detail, not ok.
	st, err := store.Open(filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(st)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	rec := httptest.NewRecorder()
	srv.healthz(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != "ng" {
		t.Fatalf("closed DB healthz: %d %q", rec.Code, rec.Body.String())
	}
}

func TestFormatBytes(t *testing.T) {
	for n, want := range map[int64]string{
		0: "0 B", 512: "512 B", 2048: "2.0 KB",
		5 << 20: "5.0 MB", 3 << 30: "3.0 GB", 2 << 40: "2.0 TB",
	} {
		if got := store.HumanBytes(n); got != want {
			t.Errorf("HumanBytes(%d)=%q want %q", n, got, want)
		}
	}
}
