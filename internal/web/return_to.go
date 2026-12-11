package web

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Login return-to. A link to a case or a submission page — pasted
// into mail, chat, a document — must survive the login wall: the
// unauthenticated GET is redirected to /login?next=…, the form
// carries it, and a successful login (forced password change
// included) lands on the page the link named.
//
// The value is attacker-controllable, so it is an allowlist, not a
// denylist: only this application's own GET pages pass, matched
// against the decoded path. That rules out open redirects
// (absolute, protocol-relative, backslash and encoded variants),
// javascript: and friends, /login and /logout themselves, and
// every POST-only action, without having to enumerate attacks.
// Anything else falls back to the dashboard.
//
// A new GET page that should be linkable must be added here.

// returnToPaths are the GET routes of server.go worth returning to.
// /login, /logout, /password (the change flow carries next itself),
// /healthz and the dev switcher are deliberately absent.
var returnToPaths = []*regexp.Regexp{
	regexp.MustCompile(`^/$`),
	regexp.MustCompile(`^/(dashboard|cases|board|reminders|handover|audit|notifications)$`),
	regexp.MustCompile(`^/cases/new$`),
	regexp.MustCompile(`^/cases/[0-9]+(/edit|/aggregate|/submit)?$`),
	regexp.MustCompile(`^/cases/[0-9]+/recipients/[0-9]+/answer$`),
	regexp.MustCompile(`^/cases/[0-9]+/attachments/[0-9]+/download$`),
	regexp.MustCompile(`^/cases/[0-9]+/recipients/[0-9]+/submission-files/[0-9]+/download$`),
	regexp.MustCompile(`^/cases/[0-9]+/export/(submissions\.zip|answers\.csv|package\.json)$`),
	regexp.MustCompile(`^/export/(all\.json|cases\.csv)$`),
	regexp.MustCompile(`^/handover/export\.csv$`),
	regexp.MustCompile(`^/filters/[0-9]+/apply$`),
	regexp.MustCompile(`^/admin/(users|orgs)(/new|/[0-9]+/edit)?$`),
	regexp.MustCompile(`^/admin/(users/import|orgs/external/import)$`),
}

// safeReturnTo validates a raw next value and returns the local
// path (query preserved) to redirect to, or "" when it is not one
// of this application's GET pages.
func safeReturnTo(raw string) string {
	if raw == "" || len(raw) > 2048 || !strings.HasPrefix(raw, "/") {
		return ""
	}
	// No controls or backslashes anywhere, raw or encoded, and no
	// raw space: they have no place in a link this application
	// issued, and they are the usual smuggling route past redirect
	// checks. (An encoded space stays legal — a search keyword may
	// contain one.)
	if strings.Contains(raw, " ") {
		return ""
	}
	for _, s := range []string{raw, decodedOrEmpty(raw)} {
		if s == "" {
			return ""
		}
		for _, c := range s {
			if c < 0x20 || c == 0x7f || c == '\\' {
				return ""
			}
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Opaque != "" || u.User != nil {
		return ""
	}
	// u.Path is decoded, so /%2f%2fevil.example and /cases/%2e%2e/
	// are judged as what they are. The allowlist then decides.
	allowed := false
	for _, re := range returnToPaths {
		if re.MatchString(u.Path) {
			allowed = true
			break
		}
	}
	if !allowed {
		return ""
	}
	if u.RawQuery != "" {
		if _, err := url.ParseQuery(u.RawQuery); err != nil {
			return ""
		}
		return u.Path + "?" + u.RawQuery
	}
	return u.Path
}

func decodedOrEmpty(raw string) string {
	s, err := url.PathUnescape(raw)
	if err != nil {
		return ""
	}
	return s
}

// requestReturnTo is the next value for the page being requested,
// or "" when the request is not a plain page GET worth returning
// to (the dashboard and the root need no next: they are where a
// login lands anyway).
func requestReturnTo(r *http.Request) string {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return ""
	}
	next := safeReturnTo(r.URL.RequestURI())
	if next == "/" || next == "/dashboard" {
		return ""
	}
	return next
}

// withNext appends a validated next to a local path.
func withNext(path, next string) string {
	if next == "" {
		return path
	}
	return path + "?next=" + url.QueryEscape(next)
}

// returnOrDashboard is where a finished login or password change
// goes: the validated next, else the dashboard.
func returnOrDashboard(next string) string {
	if next == "" {
		return "/dashboard"
	}
	return next
}
