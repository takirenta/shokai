package web

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"shokai/internal/auth"
	"shokai/internal/model"
)

// Initial-password expiry over HTTP (0028): an expired password
// creates no session and continues none, the plain message is
// reachable only with the right password, a legacy account with no
// expiry still signs in, and a reissue is the recovery. The store
// side — generation, stamping, clearing, the migration — is in
// internal/store/initial_password_test.go.

const expiredMessage = "初期パスワードの有効期限が切れています。管理者にパスワードの再発行を依頼してください。"

// issuedUser makes a must-change account whose password is
// testPassword, with the expiry set to the given time (zero = the
// legacy NULL).
func issuedUser(t *testing.T, f acctWeb, email string, expires time.Time) model.User {
	t.Helper()
	hash, err := auth.HashPassword(testPassword)
	if err != nil {
		t.Fatal(err)
	}
	id, err := f.store.CreateUser(f.a, "新人 "+email, email, model.RoleStaff, hash, true)
	if err != nil {
		t.Fatal(err)
	}
	if expires.IsZero() {
		_, err = f.store.DB().Exec(
			`UPDATE users SET initial_password_expires_at=NULL WHERE id=?`, id)
	} else {
		_, err = f.store.DB().Exec(
			`UPDATE users SET initial_password_expires_at=? WHERE id=?`,
			expires.UTC().Format(time.RFC3339), id)
	}
	if err != nil {
		t.Fatal(err)
	}
	u, err := f.store.GetUserAuth(id)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func loginClient(t *testing.T, f acctWeb) (*http.Client, string) {
	t.Helper()
	client := noRedirectClient(t)
	status, _, body := doNoRedirect(t, client, http.MethodGet, f.base+"/login", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /login = %d", status)
	}
	return client, csrfFrom(t, body)
}

func postLogin(t *testing.T, f acctWeb, client *http.Client, csrf, email, password string) (int, string, string) {
	t.Helper()
	return doNoRedirect(t, client, http.MethodPost, f.base+"/login", url.Values{
		"login_id": {email}, "password": {password}, "csrf_token": {csrf}})
}

func sessionCount(t *testing.T, f acctWeb, userID int64) int {
	t.Helper()
	var n int
	if err := f.store.DB().QueryRow(
		`SELECT COUNT(*) FROM sessions WHERE user_id=?`, userID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestExpiredInitialPasswordLogin(t *testing.T) {
	f := newAcctWeb(t)
	user := issuedUser(t, f, "expired@example.jp", time.Now().Add(-time.Hour))
	client, csrf := loginClient(t, f)

	// The login page states the deadline and the way out up front.
	_, _, page := doNoRedirect(t, client, http.MethodGet, f.base+"/login", nil)
	for _, want := range []string{"発行から30日", "管理者に再発行を依頼", "メールでの再設定はありません", "ロックの解除"} {
		if !strings.Contains(page, want) {
			t.Errorf("login page lacks %q", want)
		}
	}

	// A wrong password learns nothing: the generic refusal, exactly
	// as for an ID that does not exist.
	for _, attempt := range []struct{ email, password string }{
		{user.Email, "not-the-password"},
		{"nobody@example.jp", testPassword},
	} {
		status, _, body := postLogin(t, f, client, csrf, attempt.email, attempt.password)
		if status != http.StatusUnauthorized ||
			!strings.Contains(body, "ログインIDまたはパスワードが正しくありません") ||
			strings.Contains(body, expiredMessage) {
			t.Errorf("attempt %s = %d, expiry disclosed or wrong message:\n%s",
				attempt.email, status, body)
		}
	}

	// The right password gets the plain message, and nothing else:
	// no session, no recorded login.
	status, loc, body := postLogin(t, f, client, csrf, user.Email, testPassword)
	if status != http.StatusUnauthorized || loc != "" || !strings.Contains(body, expiredMessage) {
		t.Fatalf("expired login = %d %q:\n%s", status, loc, body)
	}
	if sessionCount(t, f, user.ID) != 0 {
		t.Error("expired password created a session")
	}
	if u, _ := f.store.GetUserAuth(user.ID); !u.LastLoginAt.IsZero() {
		t.Error("expired password recorded a login")
	}
	// The audit says what happened without the password.
	var n int
	if err := f.store.DB().QueryRow(`SELECT COUNT(*) FROM audit_log
		WHERE action='auth.login_failed' AND detail LIKE '%初期パスワードの有効期限切れ%'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("expiry audit rows %d %v", n, err)
	}
	if err := f.store.DB().QueryRow(`SELECT COUNT(*) FROM audit_log WHERE detail LIKE '%'||?||'%'`,
		testPassword).Scan(&n); err != nil || n != 0 {
		t.Errorf("password in the audit log: %d %v", n, err)
	}
	// The reservation was not given back: expired tries count toward
	// the lock like any other failure (one wrong, one expired so far
	// from this address).
	if f.srv.limiter.lockedUser(user.Email) {
		t.Error("locked after two attempts")
	}
	for i := 0; i < 3; i++ {
		postLogin(t, f, client, csrf, user.Email, testPassword)
	}
	status, _, body = postLogin(t, f, client, csrf, user.Email, testPassword)
	if status != http.StatusUnauthorized || !strings.Contains(body, "一時的にロックされています") ||
		!strings.Contains(body, "10分ほど待って") || !strings.Contains(body, "管理者にロックの解除を依頼") {
		t.Errorf("locked login = %d:\n%s", status, body)
	}
}

// The lock message is the same for an ID with no account, so it
// confirms nothing about who exists.
func TestLoginLockMessageForUnknownID(t *testing.T) {
	f := newAcctWeb(t)
	client, csrf := loginClient(t, f)
	var body string
	for i := 0; i < loginMaxFailures+1; i++ {
		_, _, body = postLogin(t, f, client, csrf, "ghost@example.jp", "guessing-away")
	}
	if !strings.Contains(body, "一時的にロックされています") ||
		!strings.Contains(body, "管理者にロックの解除を依頼") {
		t.Errorf("unknown ID lock:\n%s", body)
	}
}

func TestInitialPasswordSessionAndChange(t *testing.T) {
	f := newAcctWeb(t)

	// Legacy: no expiry recorded, still signs in and is sent to change
	// the password, with the page saying why there is no deadline.
	legacy := issuedUser(t, f, "legacy@example.jp", time.Time{})
	client, csrf := loginClient(t, f)
	status, loc, _ := postLogin(t, f, client, csrf, legacy.Email, testPassword)
	if status != http.StatusSeeOther || loc != "/password" {
		t.Fatalf("legacy login = %d %q", status, loc)
	}
	_, _, body := doNoRedirect(t, client, http.MethodGet, f.base+"/password", nil)
	if !strings.Contains(body, "期限の記録がない") {
		t.Errorf("legacy password page:\n%s", body)
	}

	// A live issued password: the change screen shows its deadline and
	// only the rules actually enforced.
	user := issuedUser(t, f, "fresh@example.jp", time.Now().Add(24*time.Hour))
	client, csrf = loginClient(t, f)
	if status, loc, _ := postLogin(t, f, client, csrf, user.Email, testPassword); status != http.StatusSeeOther || loc != "/password" {
		t.Fatalf("fresh login = %d %q", status, loc)
	}
	status, _, body = doNoRedirect(t, client, http.MethodGet, f.base+"/password", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /password = %d", status)
	}
	for _, want := range []string{
		"12文字以上", "ログインIDと同じ文字列と、今のパスワードと同じものは使えません",
		"文字の種類の決まりはありません", "ほかのシステムで使っているパスワードは使わず",
		"誰にも教えないでください", "一度きり", "有効期限は",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("password page lacks %q", want)
		}
	}

	// The deadline passes under the open session: the session does not
	// carry them, and it is gone rather than merely refused once.
	if _, err := f.store.DB().Exec(`UPDATE users SET initial_password_expires_at=? WHERE id=?`,
		time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), user.ID); err != nil {
		t.Fatal(err)
	}
	status, loc, _ = doNoRedirect(t, client, http.MethodGet, f.base+"/password", nil)
	if status != http.StatusSeeOther || !strings.HasPrefix(loc, "/login") {
		t.Errorf("session past the deadline = %d %q", status, loc)
	}
	if sessionCount(t, f, user.ID) != 0 {
		t.Error("expired session left in the database")
	}

	// Changing it in time clears the deadline and the issued password.
	user = issuedUser(t, f, "changer@example.jp", time.Now().Add(24*time.Hour))
	client, csrf = loginClient(t, f)
	postLogin(t, f, client, csrf, user.Email, testPassword)
	_, _, body = doNoRedirect(t, client, http.MethodGet, f.base+"/password", nil)
	const own = "my-own-password-2026"
	status, loc, _ = doNoRedirect(t, client, http.MethodPost, f.base+"/password", url.Values{
		"csrf_token": {csrfFrom(t, body)}, "current_password": {testPassword},
		"new_password": {own}, "new_password_confirm": {own}})
	if status != http.StatusSeeOther {
		t.Fatalf("password change = %d %q", status, loc)
	}
	u, _ := f.store.GetUserAuth(user.ID)
	if u.MustChangePassword || !u.InitialPasswordExpiresAt.IsZero() {
		t.Errorf("after own change %+v", u)
	}
	if ok, _ := auth.VerifyPassword(testPassword, u.PasswordHash); ok {
		t.Error("the issued password still works after the change")
	}
	if ok, _ := auth.VerifyPassword(own, u.PasswordHash); !ok {
		t.Error("the chosen password does not verify")
	}
	// And the session it reissued is an ordinary one.
	if status, _, _ := doNoRedirect(t, client, http.MethodGet, f.base+"/dashboard", nil); status != http.StatusOK {
		t.Errorf("dashboard after change = %d", status)
	}
}

// lockedBuffer is an access-log sink the server goroutines can write
// while the test reads.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var issuedPasswordRe = regexp.MustCompile(`[0-9A-HJKMNP-TV-Z]{4}(-[0-9A-HJKMNP-TV-Z]{4}){3}`)

func TestAdminCreateAndReissueExpiry(t *testing.T) {
	f := newAcctWeb(t)
	logs := &lockedBuffer{}
	f.srv.logger = &jsonLogger{w: logs}
	admin := f.login(t, f.admin.Email)
	_, page := get(t, admin, f.base+"/admin/users/new")
	csrf := csrfFrom(t, page)

	status, body := postForm(t, admin, f.base+"/admin/users", url.Values{
		"csrf_token": {csrf}, "name": {"新人"}, "email": {"new@example.jp"},
		"role": {model.RoleStaff}, "org_id": {fmt.Sprint(f.a)}})
	if status != http.StatusOK {
		t.Fatalf("create = %d:\n%s", status, body)
	}
	pw := issuedPasswordRe.FindString(body)
	if pw == "" {
		t.Fatalf("no grouped initial password on the result page:\n%s", body)
	}
	user, err := f.store.GetUserByLoginID("new@example.jp")
	if err != nil || !user.MustChangePassword || user.InitialPasswordExpiresAt.IsZero() ||
		user.InitialPasswordExpiredAt(time.Now()) {
		t.Fatalf("created %+v %v", user, err)
	}
	if ok, _ := auth.VerifyPassword(pw, user.PasswordHash); !ok {
		t.Fatal("shown password does not verify")
	}

	// Expire it and lock both forms, then check the list data the
	// administrator sees before reissuing.
	if _, err := f.store.DB().Exec(`UPDATE users SET initial_password_expires_at=? WHERE id=?`,
		time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CreateSession(user.ID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < loginMaxFailures; i++ {
		f.srv.limiter.fail(user.Email + "|192.0.2.1")
		f.srv.limiter.fail(passwordChangeKey(user.ID))
	}
	data, err := f.srv.adminUsersSearch(0, user.Email, "")
	if err != nil || len(data.Users) != 1 {
		t.Fatalf("admin list %+v %v", data, err)
	}
	row := data.Users[0]
	if row.InitialPasswordExpiresAt.IsZero() || !row.User.InitialPasswordExpiredAt(time.Now()) || !row.Locked {
		t.Errorf("admin row does not show the expired, locked account: %+v", row)
	}

	_, page = get(t, admin, f.base+"/admin/users")
	status, body = postForm(t, admin,
		fmt.Sprintf("%s/admin/users/%d/reset-password", f.base, user.ID), url.Values{
			"csrf_token": {csrfFrom(t, page)}, "confirm_required": {"1"}, "confirm": {"1"}})
	if status != http.StatusOK {
		t.Fatalf("reissue = %d:\n%s", status, body)
	}
	reissued := issuedPasswordRe.FindString(body)
	if reissued == "" || reissued == pw {
		t.Fatalf("reissued password %q (was %q)", reissued, pw)
	}
	u, _ := f.store.GetUserAuth(user.ID)
	if !u.MustChangePassword || u.InitialPasswordExpiresAt.IsZero() ||
		u.InitialPasswordExpiredAt(time.Now()) {
		t.Errorf("after reissue %+v", u)
	}
	if sessionCount(t, f, user.ID) != 0 {
		t.Error("reissue kept a session")
	}
	if f.srv.limiter.lockedUser(user.Email) || f.srv.limiter.locked(passwordChangeKey(user.ID)) {
		t.Error("reissue left the account locked")
	}
	if ok, _ := auth.VerifyPassword(reissued, u.PasswordHash); !ok {
		t.Error("reissued password does not verify")
	}
	if ok, _ := auth.VerifyPassword(pw, u.PasswordHash); ok {
		t.Error("the expired password still verifies")
	}

	// Neither plaintext is in the database, the audit log, the access
	// log or the full export.
	_, export := get(t, admin, f.base+"/export/all.json")
	for _, plain := range []string{pw, reissued} {
		var n int
		if err := f.store.DB().QueryRow(`SELECT
			(SELECT COUNT(*) FROM users WHERE password_hash LIKE '%'||?||'%')
			+ (SELECT COUNT(*) FROM audit_log WHERE detail LIKE '%'||?||'%')`,
			plain, plain).Scan(&n); err != nil || n != 0 {
			t.Errorf("plaintext stored somewhere: %d %v", n, err)
		}
		if strings.Contains(logs.String(), plain) {
			t.Error("plaintext in the access log")
		}
		if strings.Contains(export, plain) || strings.Contains(export, u.PasswordHash) {
			t.Error("plaintext or hash in the full export")
		}
	}
	// The reissued password signs in and lands on the change screen.
	client, loginCSRF := loginClient(t, f)
	if status, loc, _ := postLogin(t, f, client, loginCSRF, user.Email, reissued); status != http.StatusSeeOther || loc != "/password" {
		t.Errorf("login with the reissued password = %d %q", status, loc)
	}
}
