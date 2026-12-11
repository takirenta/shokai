package web

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
)

// Authentication & authorization (architecture doc §3, §5).
//
// Real authentication is the default: server-side sessions in the
// sessions table, Argon2id password hashes, a CSRF token bound to
// each session, and role checks on mutating routes.
//
// DEV ONLY escape hatch: with SHOKAI_DEV_AUTH=1 the server skips
// passwords and restores the scaffold's cookie user switcher. It is
// off by default and must never be enabled in a real deployment.

type ctxKey string

const (
	userCtxKey    ctxKey = "currentUser"
	csrfCtxKey    ctxKey = "csrfToken"
	sessionCtxKey ctxKey = "sessionID"
)

const (
	sessionCookieName = "shokai_session"
	loginCSRFCookie   = "shokai_login_csrf"
	devCSRFCookie     = "shokai_dev_csrf"
	devUserCookie     = "shokai_dev_user"

	// Session lifetimes (architecture doc §3.3): idle 8h from last
	// access, absolute 24h from issue. Login reissues the session;
	// logout destroys it server-side immediately.
	sessionIdleTimeout     = 8 * time.Hour
	sessionAbsoluteTimeout = 24 * time.Hour
	sessionTouchInterval   = time.Minute
)

// authEnabled reports whether the DEV ONLY auth bypass is on.
func authDevEnabled() bool { return os.Getenv("SHOKAI_DEV_AUTH") == "1" }

// currentUser returns the acting user for the request.
func currentUser(r *http.Request) model.User {
	if u, ok := r.Context().Value(userCtxKey).(model.User); ok {
		return u
	}
	return model.User{}
}

// csrfToken returns the CSRF token to embed in forms for this request.
func csrfToken(r *http.Request) string {
	if t, ok := r.Context().Value(csrfCtxKey).(string); ok {
		return t
	}
	return ""
}

func sessionID(r *http.Request) string {
	if s, ok := r.Context().Value(sessionCtxKey).(string); ok {
		return s
	}
	return ""
}

func withAuthCtx(r *http.Request, user model.User, csrf, sessID string) *http.Request {
	ctx := context.WithValue(r.Context(), userCtxKey, user)
	ctx = context.WithValue(ctx, csrfCtxKey, csrf)
	ctx = context.WithValue(ctx, sessionCtxKey, sessID)
	if state := stateOf(r); state != nil {
		state.userID = user.ID              // for the access log (middleware.go)
		state.user, state.csrf = user, csrf // for the error page (server.go)
	}
	return r.WithContext(ctx)
}

// --- Roles ------------------------------------------------------------

// hasRole reports whether the user holds one of the given roles.
// Legacy sender/responder/member all count as staff.
func hasRole(u model.User, roles ...string) bool {
	role := model.EffectiveRole(u.Role)
	for _, want := range roles {
		if role == want {
			return true
		}
	}
	return false
}

// requireRole writes a 403 and returns false when the current user
// lacks all of the given roles. Mutating handlers call it first;
// authorization is enforced server-side, never by hiding UI
// (architecture doc §3.2).
func requireRole(w http.ResponseWriter, r *http.Request, roles ...string) bool {
	if hasRole(currentUser(r), roles...) {
		return true
	}
	fail(w, http.StatusForbidden, "この操作を行う権限がありません")
	return false
}

// --- Middleware ---------------------------------------------------------

// authenticate is the root middleware: it resolves the session (or
// the dev user), enforces CSRF on POSTs, and forces a password
// change for accounts flagged must_change_password.
func (srv *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		if srv.devAuth {
			srv.devAuthenticate(w, r, next)
			return
		}
		if r.URL.Path == "/login" {
			srv.loginGate(w, r, next)
			return
		}
		sess, user, ok := srv.sessionUser(w, r)
		if !ok {
			// A pasted link to a case survives the login wall
			// (return_to.go); anything that is not one of this
			// application's GET pages just goes to /login.
			http.Redirect(w, r, withNext("/login", requestReturnTo(r)), http.StatusSeeOther)
			return
		}
		// Bound and parse the body before CSRF reads it
		// (middleware.go); the session is already resolved, so an
		// unauthenticated body is never read at all.
		cleanup, ok := srv.limitAndParseBody(w, r)
		if !ok {
			return
		}
		defer cleanup()
		if r.Method == http.MethodPost && !validCSRF(r, sess.CSRFToken) {
			fail(w, http.StatusForbidden, "CSRFトークンが一致しません。画面を再読み込みしてください")
			return
		}
		r = withAuthCtx(r, user, sess.CSRFToken, sess.ID)
		if user.MustChangePassword && r.URL.Path != "/password" && r.URL.Path != "/logout" {
			http.Redirect(w, r, withNext("/password", requestReturnTo(r)), http.StatusSeeOther)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sessionUser validates the session cookie: existence, the dual
// lifetime limits (§3.3), that the account is not disabled, and that
// an issued password still in force has not expired under the
// session. It touches last_seen_at (throttled) and returns the
// session+user.
func (srv *Server) sessionUser(w http.ResponseWriter, r *http.Request) (model.Session, model.User, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return model.Session{}, model.User{}, false
	}
	sess, err := srv.store.GetSession(c.Value)
	if err != nil {
		srv.clearSessionCookie(w, r)
		return model.Session{}, model.User{}, false
	}
	now := time.Now()
	if now.Sub(sess.CreatedAt) > sessionAbsoluteTimeout || now.Sub(sess.LastSeenAt) > sessionIdleTimeout {
		_ = srv.store.DeleteSession(sess.ID)
		srv.clearSessionCookie(w, r)
		return model.Session{}, model.User{}, false
	}
	user, err := srv.store.GetUserAuth(sess.UserID)
	if err != nil || user.Disabled {
		_ = srv.store.DeleteSession(sess.ID)
		srv.clearSessionCookie(w, r)
		return model.Session{}, model.User{}, false
	}
	// An expired initial password cannot continue a session either:
	// someone who signed in and then left the password-change screen
	// open past the deadline is signed out, not carried along by the
	// session. The next login attempt with that password is what
	// tells them why and where to go (login below); nothing is said
	// here, because a bare cookie has not proved who is holding it.
	if user.InitialPasswordExpiredAt(now) {
		_ = srv.store.DeleteSession(sess.ID)
		srv.clearSessionCookie(w, r)
		return model.Session{}, model.User{}, false
	}
	if now.Sub(sess.LastSeenAt) > sessionTouchInterval {
		_ = srv.store.TouchSession(sess.ID)
	}
	return sess, user, true
}

// loginGate handles /login: it provides the anonymous CSRF token
// (double-submit cookie) for the login form, verifies it on POST,
// and passes an already-logged-in user through in the context so the
// login handler can redirect instead of showing the form.
func (srv *Server) loginGate(w http.ResponseWriter, r *http.Request, next http.Handler) {
	tok := ""
	if c, err := r.Cookie(loginCSRFCookie); err == nil {
		tok = c.Value
	}
	if tok == "" {
		t, err := store.RandomToken()
		if err != nil {
			fail(w, http.StatusInternalServerError, "トークンの生成に失敗しました")
			return
		}
		tok = t
		http.SetCookie(w, &http.Cookie{
			Name: loginCSRFCookie, Value: tok, Path: "/",
			HttpOnly: true, SameSite: http.SameSiteLaxMode,
			Secure: srv.cookieSecure(r), MaxAge: int(sessionAbsoluteTimeout.Seconds()),
		})
	}
	cleanup, ok := srv.limitAndParseBody(w, r)
	if !ok {
		return
	}
	defer cleanup()
	if r.Method == http.MethodPost && !validCSRF(r, tok) {
		fail(w, http.StatusForbidden, "CSRFトークンが一致しません。画面を再読み込みしてください")
		return
	}
	r = withAuthCtx(r, model.User{}, tok, "")
	if sess, user, ok := srv.sessionUser(w, r); ok {
		r = withAuthCtx(r, user, sess.CSRFToken, sess.ID)
	}
	next.ServeHTTP(w, r)
}

// validCSRF compares the submitted csrf_token form field with the
// expected token in constant time.
func validCSRF(r *http.Request, want string) bool {
	got := r.PostFormValue("csrf_token")
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// cookieSecure decides the Secure attribute from facts, not
// headers: this connection is TLS, or the operator said users
// arrive over HTTPS (-public-url https://… or -secure-cookies).
// X-Forwarded-Proto is never consulted.
func (srv *Server) cookieSecure(r *http.Request) bool {
	return r.TLS != nil || srv.deployment.SecureCookies || srv.deployment.publicHTTPS()
}

func (srv *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, id string) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: id, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: srv.cookieSecure(r),
		MaxAge: int(sessionAbsoluteTimeout.Seconds()),
	})
}

func (srv *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: srv.cookieSecure(r), MaxAge: -1,
	})
}

// startSession reissues the session for a user: all previous
// sessions are dropped (fixation protection, §3.3) and a fresh one
// is created and set as a cookie.
func (srv *Server) startSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	_ = srv.store.DeleteSessionsForUser(userID, "")
	sess, err := srv.store.CreateSession(userID)
	if err != nil {
		return err
	}
	srv.setSessionCookie(w, r, sess.ID)
	return nil
}

// --- Login rate limiting ---------------------------------------------
//
// Simple in-memory limiter (kept deliberately small; a restart
// resets it, which is acceptable at phase-1 scale). Keyed by
// account + source address, per architecture §3.3: 5 failures
// within 10 minutes lock the key for 10 minutes.

const (
	loginMaxFailures  = 5
	loginFailureDecay = 10 * time.Minute
	loginLockDuration = 10 * time.Minute
)

type loginAttempt struct {
	failures    int
	firstFailed time.Time
	lockedUntil time.Time
}

type loginLimiter struct {
	mu       sync.Mutex
	attempts map[string]*loginAttempt
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{attempts: map[string]*loginAttempt{}}
}

func loginKey(loginID string, r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return strings.ToLower(loginID) + "|" + host
}

// reserve counts an attempt under lock, so parallel guesses cannot
// all pass a check-then-fail window. Callers take a hashing slot
// first: a congestion refusal must never be counted here, or five
// busy retries lock a correct password out. False = locked.
func (l *loginLimiter) reserve(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for k, a := range l.attempts {
		if now.Sub(a.firstFailed) > loginFailureDecay && !now.Before(a.lockedUntil) {
			delete(l.attempts, k)
		}
	}
	a, ok := l.attempts[key]
	if ok && now.Before(a.lockedUntil) {
		return false
	}
	if !ok {
		if len(l.attempts) >= 10000 {
			// Full of other keys is not this person's failure:
			// evict the oldest entry (an unlocked one when there
			// is one) rather than refusing every new account
			// until the map drains. Under a flood large enough to
			// fill it, the oldest lock is worth less than letting
			// the office sign in.
			victim := ""
			var oldest time.Time
			for k, x := range l.attempts {
				if now.Before(x.lockedUntil) {
					continue
				}
				if victim == "" || x.firstFailed.Before(oldest) {
					victim, oldest = k, x.firstFailed
				}
			}
			if victim == "" {
				for k, x := range l.attempts {
					if victim == "" || x.lockedUntil.Before(oldest) {
						victim, oldest = k, x.lockedUntil
					}
				}
			}
			delete(l.attempts, victim)
		}
		a = &loginAttempt{firstFailed: now}
		l.attempts[key] = a
	}
	a.failures++
	if a.failures >= loginMaxFailures {
		a.lockedUntil = now.Add(loginLockDuration)
	}
	return true
}
func (l *loginLimiter) locked(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.attempts[key]
	return ok && time.Now().Before(a.lockedUntil)
}

func (l *loginLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	a, ok := l.attempts[key]
	if !ok || now.Sub(a.firstFailed) > loginFailureDecay {
		a = &loginAttempt{firstFailed: now}
		l.attempts[key] = a
	}
	a.failures++
	if a.failures >= loginMaxFailures {
		a.lockedUntil = now.Add(loginLockDuration)
	}
}

// refund gives back a reservation that never reached a password
// check (a database error), so infrastructure trouble is not a
// failed attempt either.
func (l *loginLimiter) refund(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a, ok := l.attempts[key]; ok {
		a.failures--
		if a.failures < loginMaxFailures {
			a.lockedUntil = time.Time{}
		}
		if a.failures <= 0 {
			delete(l.attempts, key)
		}
	}
}

func (l *loginLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.attempts, key)
}

// lockedUser reports whether any source address is currently locked
// for this login ID. Keys are "loginID|host" (loginKey), and a login
// ID contains no "|", so the prefix is exact.
func (l *loginLimiter) lockedUser(loginID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for key, a := range l.attempts {
		if strings.HasPrefix(key, strings.ToLower(loginID)+"|") && now.Before(a.lockedUntil) {
			return true
		}
	}
	return false
}

// unlockUser clears every limiter key of one login ID — all source
// addresses, failures as well as the lock itself, so the next wrong
// password does not instantly re-lock the person an administrator
// just let back in. Other accounts, including other accounts from
// the same address, are untouched. It returns how many keys went.
func (l *loginLimiter) unlockUser(loginID string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for key := range l.attempts {
		if strings.HasPrefix(key, strings.ToLower(loginID)+"|") {
			delete(l.attempts, key)
			n++
		}
	}
	return n
}

// passwordChangeKey is the limiter key of the change-password form.
// It is not a login ID, so unlockUser alone would leave a person who
// mistyped their current password five times locked out of the one
// screen an issued password lets them reach.
func passwordChangeKey(userID int64) string {
	return fmt.Sprintf("pwchange-%d|local", userID)
}

// unlockPasswordChange clears that key; the administrator's unlock
// and a password reissue both call it beside unlockUser.
func (l *loginLimiter) unlockPasswordChange(userID int64) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.attempts[passwordChangeKey(userID)]; !ok {
		return 0
	}
	delete(l.attempts, passwordChangeKey(userID))
	return 1
}

// --- Login / logout / password change ---------------------------------

type loginData struct {
	Error     string
	LoginID   string // kept on a failed try; the password never is
	CSRFToken string
	Next      string // validated return-to (return_to.go), may be ""
	// InitialPasswordDays is store.InitialPasswordTTL in days, filled
	// by renderLogin so the page can state the deadline without a
	// second copy of the number.
	InitialPasswordDays int
}

// loginForm serves GET /login.
func (srv *Server) loginForm(w http.ResponseWriter, r *http.Request) {
	next := safeReturnTo(r.URL.Query().Get("next"))
	if currentUser(r).ID > 0 {
		http.Redirect(w, r, returnOrDashboard(next), http.StatusSeeOther)
		return
	}
	srv.renderLogin(w, r, loginData{CSRFToken: csrfToken(r), Next: next})
}

func (srv *Server) renderLogin(w http.ResponseWriter, r *http.Request, data loginData) {
	data.InitialPasswordDays = int(store.InitialPasswordTTL.Hours() / 24)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if data.Error != "" {
		w.WriteHeader(http.StatusUnauthorized)
	}
	if err := srv.tmpl["login.html"].Execute(w, data); err != nil {
		srv.logError(r, "template_error", fmt.Sprintf("login.html: %T", err))
	}
}

// login handles POST /login.
func (srv *Server) login(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	loginID := strings.TrimSpace(r.FormValue("login_id"))
	password := r.FormValue("password")
	// Re-validated here, never trusted from the form: the hidden
	// field is as attacker-controllable as the query was.
	next := safeReturnTo(r.FormValue("next"))
	key := loginKey(loginID, r)

	failLogin := func(msg string) {
		srv.renderLogin(w, r, loginData{Error: msg, LoginID: loginID, CSRFToken: csrfToken(r), Next: next})
	}
	if len(loginID) > 254 || len(password) > 1024 {
		failLogin("ログインIDまたはパスワードが正しくありません")
		return
	}
	releaseArgon, ok := acquireArgon2(r.Context())
	if !ok {
		fail(w, http.StatusTooManyRequests, "ログイン処理が混み合っています。少し待ってから再度お試しください")
		return
	}
	defer releaseArgon()
	if !srv.limiter.reserve(key) {
		w.Header().Set("Retry-After", "600")
		// The limiter keys on the typed login ID and the source
		// address, account or no account, so saying this much
		// confirms nothing about whether the account exists — and
		// the person it is usually happening to needs the way out:
		// the lock lifts by itself, or an administrator can lift it
		// from the user list (adminUnlockUser).
		failLogin("ログインの試行が続いたため、一時的にロックされています。10分ほど待ってから再度お試しください。急ぐときは管理者にロックの解除を依頼してください。")
		return
	}

	user, err := srv.store.GetUserByLoginID(loginID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		srv.limiter.refund(key)
		fail(w, http.StatusInternalServerError, "ログイン処理に失敗しました。少し待ってから再度お試しください")
		return
	}
	verified := false
	if err == nil && !user.Disabled && user.PasswordHash != "" {
		verified, _ = auth.VerifyPassword(password, user.PasswordHash)
	} else {
		// Run a dummy verify so unknown/disabled/uninitialized
		// accounts take the same time as a wrong password.
		_, _ = auth.VerifyPassword(password, srv.dummyHash)
	}
	if !verified {
		actor := int64(0)
		if err == nil {
			actor = user.ID
		}
		_ = srv.store.Audit(actor, "auth.login_failed", "user", actor,
			fmt.Sprintf("ログイン失敗（ID: %s）", truncateRunes(loginID, 64)))
		failLogin("ログインIDまたはパスワードが正しくありません")
		return
	}
	// The password is right but the issued password has expired.
	// This is checked only after the Argon2id verify above — same
	// hashing slot, same limiter reservation, same time as any other
	// attempt — so the plainer message below is reachable only by
	// someone who already holds the password: a wrong password, an
	// unknown ID and a disabled account all keep the generic refusal,
	// and nothing here enumerates accounts. The reservation is
	// neither refunded nor reset, so repeated tries with an expired
	// password lock like any other repeated failure; a reissue by an
	// administrator clears the lock with the password. No session is
	// created and the login is not recorded as one.
	if user.InitialPasswordExpiredAt(time.Now()) {
		_ = srv.store.Audit(user.ID, "auth.login_failed", "user", user.ID,
			fmt.Sprintf("ログイン失敗（初期パスワードの有効期限切れ、ID: %s）", truncateRunes(loginID, 64)))
		failLogin("初期パスワードの有効期限が切れています。管理者にパスワードの再発行を依頼してください。")
		return
	}

	srv.limiter.reset(key)
	_ = srv.store.RecordLogin(user.ID)
	if err := srv.startSession(w, r, user.ID); err != nil {
		fail(w, http.StatusInternalServerError, "セッションの作成に失敗しました")
		return
	}
	_ = srv.store.Audit(user.ID, "auth.login", "user", user.ID, "ログイン")
	if user.MustChangePassword {
		http.Redirect(w, r, withNext("/password", next), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, returnOrDashboard(next), http.StatusSeeOther)
}

// logout handles POST /logout: the server-side session is destroyed
// immediately (§3.3).
func (srv *Server) logout(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	if id := sessionID(r); id != "" {
		_ = srv.store.DeleteSession(id)
	}
	srv.clearSessionCookie(w, r)
	if user.ID > 0 {
		_ = srv.store.Audit(user.ID, "auth.logout", "user", user.ID, "ログアウト")
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

type passwordData struct {
	Error string
	Next  string // validated return-to carried through a forced change
}

// passwordForm serves GET /password (change password).
func (srv *Server) passwordForm(w http.ResponseWriter, r *http.Request) {
	srv.render(w, r, "password.html", "パスワード変更",
		passwordData{Next: safeReturnTo(r.URL.Query().Get("next"))})
}

// changePassword handles POST /password. On success the session is
// reissued and all other sessions of the user are dropped (§3.3).
func (srv *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	nextPage := safeReturnTo(r.FormValue("next"))
	renderErr := func(msg string) {
		srv.render(w, r, "password.html", "パスワード変更", passwordData{Error: msg, Next: nextPage})
	}
	current := r.FormValue("current_password")
	next := r.FormValue("new_password")
	if r.FormValue("new_password_confirm") != next {
		renderErr("新しいパスワード（確認）が一致しません")
		return
	}
	if len(current) > 1024 || len(next) > 1024 {
		renderErr("パスワードが長すぎます")
		return
	}
	pwKey := passwordChangeKey(user.ID)
	releaseArgon, ok := acquireArgon2(r.Context())
	if !ok {
		fail(w, http.StatusTooManyRequests, "処理が混み合っています")
		return
	}
	defer releaseArgon()
	if !srv.limiter.reserve(pwKey) {
		fail(w, http.StatusTooManyRequests, "試行が続いたため一時的にロックされています。10分ほど待ってから再度お試しください。急ぐときは管理者にロックの解除を依頼してください。")
		return
	}
	fresh, err := srv.store.GetUserAuth(user.ID)
	if err != nil {
		srv.limiter.refund(pwKey)
		fail(w, http.StatusInternalServerError, "ユーザー情報の取得に失敗しました")
		return
	}
	// The session was validated at the start of the request, but the
	// deadline can pass between then and here, and an expired issued
	// password must not be changeable into a working one. End the
	// sessions rather than leaving one the next request would drop
	// anyway. This is an authenticated account, so the plain message
	// discloses nothing.
	if fresh.InitialPasswordExpiredAt(time.Now()) {
		srv.limiter.refund(pwKey)
		_ = srv.store.DeleteSessionsForUser(user.ID, "")
		srv.clearSessionCookie(w, r)
		fail(w, http.StatusUnauthorized, "初期パスワードの有効期限が切れています。管理者にパスワードの再発行を依頼してください。")
		return
	}
	if ok, _ := auth.VerifyPassword(current, fresh.PasswordHash); !ok {
		renderErr("現在のパスワードが正しくありません")
		return
	}
	srv.limiter.reset(pwKey)
	if err := auth.ValidatePassword(next, fresh.Email, current); err != nil {
		renderErr(err.Error())
		return
	}
	hash, err := auth.HashPassword(next)
	if err != nil {
		fail(w, http.StatusInternalServerError, "パスワードの保存に失敗しました")
		return
	}
	if err := srv.store.SetPasswordHash(user.ID, hash, false); err != nil {
		fail(w, http.StatusInternalServerError, "パスワードの保存に失敗しました")
		return
	}
	// Reissue: drop every session (including the current one) and
	// start a fresh session.
	if err := srv.startSession(w, r, user.ID); err != nil {
		fail(w, http.StatusInternalServerError, "セッションの再発行に失敗しました")
		return
	}
	_ = srv.store.Audit(user.ID, "auth.password_change", "user", user.ID, "パスワードを変更")
	http.Redirect(w, r, returnOrDashboard(nextPage), http.StatusSeeOther)
}

// --- DEV ONLY user switcher (SHOKAI_DEV_AUTH=1) -------------------------

// devAuthenticate restores the scaffold behavior: the acting user is
// chosen with a cookie via the header switcher. CSRF is still
// enforced (token via a dev cookie) so forms behave the same.
func (srv *Server) devAuthenticate(w http.ResponseWriter, r *http.Request, next http.Handler) {
	tok := ""
	if c, err := r.Cookie(devCSRFCookie); err == nil {
		tok = c.Value
	}
	if tok == "" {
		t, err := store.RandomToken()
		if err != nil {
			fail(w, http.StatusInternalServerError, "トークンの生成に失敗しました")
			return
		}
		tok = t
		http.SetCookie(w, &http.Cookie{
			Name: devCSRFCookie, Value: tok, Path: "/",
			HttpOnly: true, SameSite: http.SameSiteLaxMode,
			Secure: srv.cookieSecure(r),
		})
	}
	cleanup, ok := srv.limitAndParseBody(w, r)
	if !ok {
		return
	}
	defer cleanup()
	if r.Method == http.MethodPost && r.URL.Path != "/dev/switch-user" && !validCSRF(r, tok) {
		fail(w, http.StatusForbidden, "CSRFトークンが一致しません。画面を再読み込みしてください")
		return
	}
	next.ServeHTTP(w, withAuthCtx(r, srv.devUser(r), tok, ""))
}

// devUser returns the user selected by cookie, falling back to the
// first user in the database.
func (srv *Server) devUser(r *http.Request) model.User {
	users, err := srv.store.ListUsers()
	if err != nil || len(users) == 0 {
		return model.User{Name: "（ユーザー未登録）"}
	}
	if c, err := r.Cookie(devUserCookie); err == nil {
		if id, err := strconv.ParseInt(c.Value, 10, 64); err == nil {
			for _, u := range users {
				if u.ID == id {
					return u
				}
			}
		}
	}
	return users[0]
}

// switchUser handles POST /dev/switch-user (dev only): sets the
// current-user cookie and redirects back.
func (srv *Server) switchUser(w http.ResponseWriter, r *http.Request) {
	id := r.FormValue("user_id")
	http.SetCookie(w, &http.Cookie{
		Name:     devUserCookie,
		Value:    id,
		Path:     "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: srv.cookieSecure(r),
	})
	back := r.Referer()
	if back == "" {
		back = "/cases"
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}
