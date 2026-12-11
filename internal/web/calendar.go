package web

import (
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"shokai/internal/model"
	"shokai/internal/store"
)

// The deadline calendar download: GET /calendar.ics (the unit) or
// GET /calendar.ics?scope=mine. Authenticated only — the ordinary
// session middleware covers the route, and there is deliberately
// no public, token or subscription URL: a standing unauthenticated
// address for case titles is a credential nobody would rotate.
// The person downloads the file again when they want it fresh, and
// the stable event UIDs let a calendar application replace the
// earlier copy instead of duplicating it.
//
// Times in Shokai are Japanese wall time (a date plus an optional
// HH:MM, no zone stored), so a timed deadline is read as JST and
// written in UTC — no VTIMEZONE to get wrong, and a calendar in
// any zone shows the same instant. A date without a time is an
// all-day event, never a midnight somebody invented. A timed
// event runs thirty minutes from the deadline so clients that hide
// zero-length events still show it; the summary says 期限, and the
// start is the deadline itself.

var calendarJST = time.FixedZone("JST", 9*60*60)

func (srv *Server) calendarICS(w http.ResponseWriter, r *http.Request) {
	scope := store.CalendarUnit
	filename := "shokai-deadlines.ics"
	if r.URL.Query().Get("scope") == store.CalendarMine {
		scope, filename = store.CalendarMine, "shokai-deadlines-mine.ics"
	}
	events, err := srv.store.CalendarEvents(scope, currentUser(r))
	if err != nil {
		fail(w, http.StatusInternalServerError, "カレンダーの作成に失敗しました")
		return
	}
	noStore(w) // case titles, for the person who asked, not a cache
	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	_, _ = w.Write([]byte(buildICS(events, time.Now(), func(id int64) string {
		return srv.caseURL(r, id)
	})))
}

// icsText escapes one TEXT value (RFC 5545 §3.3.11). Control
// characters other than the newline forms have no place in a
// calendar and are dropped rather than written raw.
func icsText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case ';':
			b.WriteString(`\;`)
		case ',':
			b.WriteString(`\,`)
		case '\n':
			b.WriteString(`\n`)
		default:
			if r >= 0x20 && r != 0x7f {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// icsFold folds one content line to at most 75 octets per physical
// line (RFC 5545 §3.1), continuation lines starting with one
// space, never splitting a UTF-8 rune.
func icsFold(line string) string {
	var out []string
	limit := 75
	for len(line) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(line[cut]) {
			cut--
		}
		out = append(out, line[:cut])
		line = line[cut:]
		limit = 74 // the continuation space is the 75th octet
	}
	out = append(out, line)
	return strings.Join(out, "\r\n ")
}

// icsEventUID is stable across downloads, scopes and deadline
// changes: the case, the role, and for a recipient row its unit.
func icsEventUID(e store.CalendarEvent) string {
	if e.Role == store.CalendarRoleRecipient {
		return fmt.Sprintf("shokai-case-%d-recipient-%d@shokai", e.CaseID, e.OrgID)
	}
	return fmt.Sprintf("shokai-case-%d-%s@shokai", e.CaseID, e.Role)
}

func buildICS(events []store.CalendarEvent, now time.Time, caseURL func(int64) string) string {
	var lines []string
	add := func(line string) { lines = append(lines, icsFold(line)) }
	add("BEGIN:VCALENDAR")
	add("VERSION:2.0")
	add("PRODID:-//Shokai//deadlines//JA")
	add("CALSCALE:GREGORIAN")
	stamp := now.UTC().Format("20060102T150405Z")
	for _, e := range events {
		var start, end string
		if e.Time == "" {
			day, err := time.Parse("2006-01-02", e.Date)
			if err != nil {
				continue // a stored date that does not parse gets no event
			}
			start = "DTSTART;VALUE=DATE:" + day.Format("20060102")
			end = "DTEND;VALUE=DATE:" + day.AddDate(0, 0, 1).Format("20060102")
		} else {
			at, err := time.ParseInLocation("2006-01-02 15:04", e.Date+" "+e.Time, calendarJST)
			if err != nil {
				continue
			}
			start = "DTSTART:" + at.UTC().Format("20060102T150405Z")
			end = "DTEND:" + at.Add(30*time.Minute).UTC().Format("20060102T150405Z")
		}
		add("BEGIN:VEVENT")
		add("UID:" + icsEventUID(e))
		add("DTSTAMP:" + stamp)
		add(start)
		add(end)
		add("SUMMARY:" + icsText(fmt.Sprintf("[%s] %s（%s）", e.CaseUID, e.Title, e.Label)))
		desc := []string{model.CaseKindLabel(e.Kind) + "／" + e.Label}
		if e.SenderName != "" {
			desc = append(desc, "発出元："+e.SenderName)
		}
		if e.AlsoConsolidating {
			desc = append(desc, "自部署が取りまとめでもあります")
		}
		desc = append(desc, "内容・提出先はShokaiで確認してください")
		add("DESCRIPTION:" + icsText(strings.Join(desc, "\n")))
		// The URL follows the handoff rule (the operator's
		// -public-url, else this request's own origin, never a
		// forwarded header). A relative fallback is not a URI a
		// calendar can open, so it is omitted rather than written.
		if u := caseURL(e.CaseID); strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
			add("URL:" + u)
		}
		add("END:VEVENT")
	}
	add("END:VCALENDAR")
	return strings.Join(lines, "\r\n") + "\r\n"
}
