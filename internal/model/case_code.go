package model

import (
	"regexp"
	"strings"
)

// The case code in ordinary communication. Shokai sends no mail or
// chat message, so the UID has to survive in the subject line of
// whatever the organization already uses: "[SHK-000123] 件名".
// A reply that keeps that subject can be pasted back into the
// quick-record entry, which extracts exactly this shape and then
// resolves it inside the user's visibility — the code names a case,
// it never grants access to one.
var caseUIDRe = regexp.MustCompile(`(?i)\bSHK-(?:P[1-9][0-9]*-)?[0-9]{6,}\b`)

// ValidCaseUID reports whether s is one whole case UID
// (SHK-000123 or SHK-P42-000123, either case). It is a shape check
// only: existence and visibility are the store's question, answered
// the same way for both.
func ValidCaseUID(s string) bool {
	s = strings.TrimSpace(s)
	return caseUIDRe.FindString(s) == s && s != ""
}

// CaseUIDsInText returns the distinct UIDs a pasted subject carries,
// upper-cased, in the order they appear. More than one is ambiguous
// and the caller must not guess between them.
func CaseUIDsInText(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range caseUIDRe.FindAllString(s, -1) {
		m = strings.ToUpper(m)
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

// CaseSubjectLine is the copy-ready mail/chat subject: the UID in
// brackets first, so it survives forwarding prefixes and truncation
// at the end, then an optional marker such as 催促， then the title
// collapsed to one line. Only the case's own code and title are in
// it — never a filename, location, note, hash or URL, which is what
// lets the subject travel in a real external mail (an external-origin
// case's final submission, a legacy record)
// while the case page URL stays inside.
func CaseSubjectLine(c Case, marker string) string {
	title := strings.Join(strings.Fields(c.Title), " ")
	subject := "[" + c.UID() + "]"
	if marker != "" {
		subject += "【" + marker + "】"
	}
	if title != "" {
		subject += " " + title
	}
	return subject
}
