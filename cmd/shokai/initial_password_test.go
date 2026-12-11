package main

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"shokai/internal/store"
)

// The CLI issuance paths carry the same expiry as the screens
// (0028), generated password or -password alike, and print the
// deadline beside the one display of the password.

func captureStdout(t *testing.T, run func() error) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	runErr := run()
	os.Stdout = old
	w.Close()
	out, err := io.ReadAll(r)
	r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatal(runErr)
	}
	return string(out)
}

func TestCLIInitialPasswordExpiry(t *testing.T) {
	db := filepath.Join(t.TempDir(), "shokai.db")
	out := captureStdout(t, func() error {
		return runCreateAdmin([]string{"-db", db, "-email", "admin@example.jp", "-name", "管理者"})
	})
	if !regexp.MustCompile(`初期パスワード: [0-9A-HJKMNP-TV-Z]{4}(-[0-9A-HJKMNP-TV-Z]{4}){3}`).MatchString(out) {
		t.Errorf("create-admin did not print a grouped initial password:\n%s", out)
	}
	if !strings.Contains(out, "初期パスワードの有効期限: ") || !strings.Contains(out, "日本時間") {
		t.Errorf("create-admin did not print the deadline:\n%s", out)
	}

	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	u, err := st.GetUserByLoginID("admin@example.jp")
	if err != nil || !u.MustChangePassword || u.InitialPasswordExpiresAt.IsZero() ||
		u.InitialPasswordExpiredAt(time.Now()) {
		t.Fatalf("created administrator %+v %v", u, err)
	}
	// Expire it: reset-password is the recovery when nobody can sign
	// in to the admin screen.
	if _, err := st.DB().Exec(`UPDATE users SET initial_password_expires_at=? WHERE id=?`,
		time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), u.ID); err != nil {
		t.Fatal(err)
	}
	st.Close()

	// A password given with -password is an issued password too.
	out = captureStdout(t, func() error {
		return runResetPassword([]string{"-db", db, "-email", "admin@example.jp",
			"-password", "given-on-the-command-line"})
	})
	if strings.Contains(out, "given-on-the-command-line") {
		t.Error("reset-password echoed the given password")
	}
	if !strings.Contains(out, "初期パスワードの有効期限: ") ||
		!strings.Contains(out, "最大10分待つか、管理画面でロックを解除") {
		t.Errorf("reset-password output:\n%s", out)
	}
	st, err = store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	u, err = st.GetUserByLoginID("admin@example.jp")
	if err != nil || !u.MustChangePassword || u.InitialPasswordExpiresAt.IsZero() ||
		u.InitialPasswordExpiredAt(time.Now()) {
		t.Errorf("after CLI reissue %+v %v", u, err)
	}
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM audit_log WHERE detail LIKE '%given-on-the-command-line%'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("given password in the audit log: %d %v", n, err)
	}
}
