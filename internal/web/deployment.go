package web

import (
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// Explicit deployment configuration (the serve command's
// -public-url / -secure-cookies / -log-file flags).
//
// Shokai itself speaks plain HTTP. A deployment that users reach
// over HTTPS puts a TLS-terminating reverse proxy in front, and the
// application cannot see that from the request — and must not guess
// it from X-Forwarded-* headers, which any direct caller can spoof.
// So the operator states the facts once, at startup:
//
//   - PublicURL is the origin users actually open. Copy-ready
//     announcement/reminder URLs are built from it verbatim, and an
//     https origin turns on Secure cookies and HSTS.
//   - SecureCookies forces Secure cookies without a public URL
//     (a TLS proxy whose address the operator does not want baked
//     into copied texts).
//   - LogWriter receives the JSON access/error log (middleware.go);
//     nil discards it, which is what tests and embedded use get. The
//     serve command always sets it (stderr, or the -log-file).
//
// Nothing here trusts a proxy header, ever: the session's source
// address, the login limiter and the audit log keep keying off
// RemoteAddr, which behind a proxy is the proxy's address. That is
// a stated limitation of proxy deployment, not a bug to paper over
// with a spoofable header.
type Deployment struct {
	// PublicURL is a normalized absolute origin with no trailing
	// slash ("https://shokai.example.jp"), or "". Build it with
	// ParseDeployment; the routes assume the root of the origin,
	// so a path prefix is rejected rather than half-supported.
	PublicURL     string
	SecureCookies bool
	LogWriter     io.Writer
}

// ParseDeployment validates the operator's -public-url and
// -secure-cookies into a Deployment. A broken combination is a
// startup error, not a runtime surprise: in particular Secure
// cookies under a plain-http public URL would make login silently
// impossible (the browser never sends the cookie back), so it is
// refused here.
func ParseDeployment(publicURL string, secureCookies bool) (Deployment, error) {
	d := Deployment{SecureCookies: secureCookies}
	raw := strings.TrimSpace(publicURL)
	if raw == "" {
		return d, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return Deployment{}, fmt.Errorf("-public-url がURLとして読めません: %q", publicURL)
	}
	bad := func(why string) (Deployment, error) {
		return Deployment{}, fmt.Errorf("-public-url が不正です（%s）: %q。例: https://shokai.example.jp", why, publicURL)
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return bad("http または https の絶対URLが必要です")
	case u.Opaque != "" || u.Host == "" || u.Hostname() == "":
		return bad("ホスト名が必要です")
	case u.User != nil:
		return bad("利用者名・パスワードは含められません")
	case u.Path != "" && u.Path != "/":
		// Every route, cookie and redirect assumes the root; a
		// prefix would produce copied URLs that look right and an
		// application that does not work under it.
		return bad("パスは含められません。Shokaiはオリジンのルートで公開してください")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return bad("クエリやフラグメントは含められません")
	case strings.ContainsAny(u.Host, " \t\r\n%\\"):
		return bad("ホスト名に使えない文字があります")
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return bad("ポート番号が範囲外です")
		}
	}
	if secureCookies && u.Scheme == "http" {
		return Deployment{}, fmt.Errorf("-secure-cookies と http の -public-url は併用できません。Secureクッキーはhttpではブラウザから送り返されず、ログインできなくなります（%q）", publicURL)
	}
	d.PublicURL = u.Scheme + "://" + u.Host
	return d, nil
}

// publicHTTPS reports whether users reach the app over HTTPS, as
// the operator stated it.
func (d Deployment) publicHTTPS() bool { return strings.HasPrefix(d.PublicURL, "https://") }

// Warnings returns the startup warnings for serving this
// deployment on addr: combinations that work but expose more than
// the operator may think. Broken combinations never get here —
// ParseDeployment refuses them.
func (d Deployment) Warnings(addr string) []string {
	var out []string
	loopback := listenIsLoopback(addr)
	switch {
	case d.PublicURL != "" && !d.publicHTTPS():
		out = append(out, "警告: -public-url が http です。ログイン情報とセッションが暗号化されずに流れます。組織内ネットワークの外には公開しないでください")
	case d.PublicURL == "" && !loopback && !d.SecureCookies:
		out = append(out, "警告: ループバック以外で平文HTTPのまま待ち受け、-public-url も未設定です。ログイン情報とセッションが暗号化されません。TLS終端プロキシの背後に置く場合は -public-url https://… を、そうでなければ組織内ネットワーク限定にしてください")
	case d.publicHTTPS() && !loopback:
		out = append(out, "注意: -public-url は https ですが、Shokai自体はループバック以外でも平文HTTPを受け付けます。プロキシを経由しない直接接続を、待ち受けアドレス（-addr 127.0.0.1:…）かファイアウォールで塞いでください")
	}
	return out
}

// listenIsLoopback reports whether addr binds only the loopback
// interface. An empty host binds everything; a name other than
// localhost is treated as reachable, because what it resolves to
// is not this function's to assume. An address that does not parse
// is the listener's error to report, so it draws no warning here.
func listenIsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return true
	}
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
