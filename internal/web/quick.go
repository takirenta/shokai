package web

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"shokai/internal/model"
)

// Quick-record entry: paste the subject of the mail or chat message
// that just arrived — or a bare UID, or a Shokai URL — and land on
// the action that records it. Shokai still sends and receives
// nothing; this only removes the search between "the reply came"
// and the ledger screen.
//
// The pasted text is never trusted as an address. A URL contributes
// only the numeric case (and, for an answer URL, recipient) ID from
// its path: scheme, host, query and fragment are discarded and the
// redirect is always rebuilt as a local path, so this cannot become
// an open redirect. A subject contributes its one UID; two UIDs are
// ambiguous and are not guessed between. Malformed, nonexistent and
// invisible all answer the same 404 with the same words.

var (
	quickCasePathRe   = regexp.MustCompile(`^/cases/([0-9]+)(?:/.*)?$`)
	quickAnswerPathRe = regexp.MustCompile(`^/cases/([0-9]+)/recipients/([0-9]+)/answer/?$`)
)

const quickNotFound = "該当する案件が見つかりません。件名・UID・案件ページのURLを確認してください"

// parseQuickInput extracts either a case ID (with an optional
// recipient hint) from a lone URL/path, or the single UID from a
// subject. ok is false for anything else.
func parseQuickInput(raw string) (caseID, recipientID int64, uid string, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || utf8.RuneCountInString(raw) > 4096 {
		return 0, 0, "", false
	}
	if !strings.ContainsAny(raw, " \t\r\n") &&
		(strings.HasPrefix(raw, "/") || strings.Contains(raw, "://")) {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https") ||
			(u.Scheme != "" && u.Host == "") {
			return 0, 0, "", false
		}
		// u.Path is already unescaped by url.Parse; a path that
		// only becomes /cases/N after unescaping still yields just
		// the number, and the redirect is rebuilt locally below.
		if m := quickAnswerPathRe.FindStringSubmatch(u.Path); m != nil {
			caseID, _ = strconv.ParseInt(m[1], 10, 64)
			recipientID, _ = strconv.ParseInt(m[2], 10, 64)
			return caseID, recipientID, "", caseID > 0
		}
		if m := quickCasePathRe.FindStringSubmatch(u.Path); m != nil {
			caseID, _ = strconv.ParseInt(m[1], 10, 64)
			return caseID, 0, "", caseID > 0
		}
		return 0, 0, "", false
	}
	uids := model.CaseUIDsInText(raw)
	if len(uids) != 1 {
		return 0, 0, "", false
	}
	return 0, 0, uids[0], true
}

// quickAction is the recording screen this user may actually use
// for one recipient row, under the same rules as loadAnswerContext:
// the unit itself, the consolidating unit's explicit file proxy, or
// the external-outgoing proxy (the counterparty never logs in).
// Internal form input has no proxy. "" when the window is closed
// (draft, terminal, 確認中, 完了・該当なし・対象外) or the row is
// somebody else's.
func quickAction(c model.Case, rec model.Recipient, user model.User) string {
	owner := caseOwnedByOrg(c, nil, user.OrgID)
	path := fmt.Sprintf("/cases/%d/recipients/%d/answer", c.ID, rec.ID)
	switch {
	case c.Kind == model.CaseKindExternalOutgoing:
		if owner && submissionEditable(c, rec, true) {
			return path
		}
	case rec.OrgID == user.OrgID:
		if submissionEditable(c, rec, false) {
			return path
		}
	case owner && !c.IsForm() && submissionEditable(c, rec, true):
		return path + "?proxy=1"
	}
	return ""
}

// quickDestination picks where a resolved case takes this user: the
// recipient an answer URL named, when they may act on it; their own
// unit's submission/answer screen; for the consolidating unit, the
// one proxy row that is open, or the bulk reference recording scoped
// to the case when several file rows are; otherwise the case page.
// Viewers and watchers read the case page.
func quickDestination(c model.Case, recipients []model.Recipient, user model.User, hintRecipientID int64) string {
	detail := fmt.Sprintf("/cases/%d", c.ID)
	if !hasRole(user, model.RoleAdmin, model.RoleStaff) {
		return detail
	}
	for _, rec := range recipients {
		if hintRecipientID > 0 && rec.ID == hintRecipientID {
			if action := quickAction(c, rec, user); action != "" {
				return action
			}
		}
	}
	for _, rec := range recipients {
		if rec.OrgID == user.OrgID && c.Kind != model.CaseKindExternalOutgoing {
			if action := quickAction(c, rec, user); action != "" {
				return action
			}
		}
	}
	var proxy []string
	for _, rec := range recipients {
		if rec.OrgID == user.OrgID && c.Kind != model.CaseKindExternalOutgoing {
			continue // a unit never proxy-registers itself
		}
		if action := quickAction(c, rec, user); action != "" {
			proxy = append(proxy, action)
		}
	}
	switch {
	case len(proxy) == 1:
		return proxy[0]
	case len(proxy) > 1 && !c.IsForm():
		return "/bulk-references?case=" + url.QueryEscape(c.UID())
	}
	return detail
}

type quickData struct {
	Query string
	Error string
}

// quickForm serves GET /quick.
func (srv *Server) quickForm(w http.ResponseWriter, r *http.Request) {
	srv.render(w, r, "quick.html", "クイック記録", quickData{})
}

// quickAgain re-renders the paste box with the pasted text still in
// it, at the same status the plain error carried. Malformed,
// nonexistent and invisible keep the same words.
func (srv *Server) quickAgain(w http.ResponseWriter, r *http.Request, q string) {
	srv.renderStatus(w, r, http.StatusNotFound, "quick.html", "クイック記録",
		quickData{Query: q, Error: quickNotFound})
}

// quickJump handles POST /quick.
func (srv *Server) quickJump(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusNotFound, quickNotFound)
		return
	}
	q := r.FormValue("q")
	caseID, recipientID, uid, ok := parseQuickInput(q)
	if !ok {
		srv.quickAgain(w, r, q)
		return
	}
	user := currentUser(r)
	var c model.Case
	var err error
	if uid != "" {
		c, err = srv.store.GetCaseVisibleByUID(uid, user.OrgID, user.ID)
	} else {
		c, err = srv.store.GetCaseVisible(caseID, user.OrgID, user.ID)
	}
	if err != nil {
		srv.quickAgain(w, r, q)
		return
	}
	recipients, err := srv.store.ListRecipients(c.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "担当先の取得に失敗しました")
		return
	}
	http.Redirect(w, r, quickDestination(c, recipients, user, recipientID), http.StatusSeeOther)
}
