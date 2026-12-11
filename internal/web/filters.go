package web

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Case-list filtering and saved filters (S-01, as extended by
// J-04). The list conditions are plain request parameters — a saved
// filter is nothing but a named, stored set of those parameters.
// No query language is introduced (J-04).

// deadlineSoonDays is the D-02 due-soon threshold in days: cases
// whose deadline falls within this many days are "期限が近い".
// D-02 asks for a configurable threshold with 3 days as the
// example; it is read from SHOKAI_DEADLINE_SOON_DAYS, default 3.
func deadlineSoonDays() int {
	if v := os.Getenv("SHOKAI_DEADLINE_SOON_DAYS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return 3
}

// todayAndSoonLimit returns today and the last "due soon" day as
// ISO dates, in local time (deadlines are plain dates).
func todayAndSoonLimit() (today, soonLimit string) {
	now := time.Now()
	today = now.Format("2006-01-02")
	soonLimit = now.AddDate(0, 0, deadlineSoonDays()).Format("2006-01-02")
	return today, soonLimit
}

// caseFilterFromValues reads the case-list conditions out of query
// or form values. Unknown or malformed values are dropped, never
// trusted.
func caseFilterFromValues(v url.Values) store.CaseFilter {
	f := store.CaseFilter{}
	if dir := v.Get("direction"); dir == model.DirectionOutgoing || dir == model.DirectionIncoming {
		f.Direction = dir
	}
	if k := v.Get("kind"); k == model.CaseKindInternal || k == model.CaseKindExternalIncoming || k == model.CaseKindExternalOutgoing {
		f.Kind = k
	}
	f.Query = strings.TrimSpace(v.Get("q"))
	if st := v.Get("status"); st != "" {
		// Whitelist against both directions' workflows.
		switch st {
		case model.CaseDraft, model.CaseSent, model.CaseClosed,
			model.CaseNotStarted, model.CaseInProgress, model.CaseInReview, model.CaseAnswered, model.CaseCancelled:
			f.Status = st
		}
	}
	if owner, err := strconv.ParseInt(v.Get("owner"), 10, 64); err == nil && owner > 0 {
		f.OwnerUserID = owner
	}
	if dl := v.Get("deadline"); dl == "overdue" || dl == "soon" {
		f.Deadline = dl
	}
	f.Review = v.Get("review") != ""
	if a := v.Get("archived"); a == "only" || a == "all" {
		f.Archived = a
	}
	f.OpenOnly = v.Get("open") != ""
	// The deadline period: plain ISO dates only, anything else
	// dropped. Ends given the wrong way round are swapped and the
	// form shows the period actually applied, rather than an empty
	// list that looks like missing cases.
	f.DeadlineFrom = isoDateOrEmpty(v.Get("from"))
	f.DeadlineTo = isoDateOrEmpty(v.Get("to"))
	if f.DeadlineFrom != "" && f.DeadlineTo != "" && f.DeadlineFrom > f.DeadlineTo {
		f.DeadlineFrom, f.DeadlineTo = f.DeadlineTo, f.DeadlineFrom
	}
	f.IncludeUndated = v.Get("undated") != ""
	if id, err := strconv.ParseInt(v.Get("owner_org"), 10, 64); err == nil && id > 0 {
		f.OwnerOrgID = id
	}
	if id, err := strconv.ParseInt(v.Get("recipient_org"), 10, 64); err == nil && id > 0 {
		f.RecipientOrgID = id
	}
	f.Waiting = v.Get("waiting") != ""
	f.Mine = v.Get("mine") != ""
	f.Consolidating = v.Get("consolidating") != ""
	f.Today, f.SoonLimit = todayAndSoonLimit()
	// An explicit due-soon window (the dashboard's 今後14日 link)
	// overrides the configured default for this request only.
	if n, err := strconv.Atoi(v.Get("days")); err == nil && n >= 1 && n <= 90 {
		f.SoonDays = n
		f.SoonLimit = time.Now().AddDate(0, 0, n).Format("2006-01-02")
	}
	return f
}

// caseFilterValues serializes a filter back into list parameters —
// the exact form stored in a saved filter and used in links.
func caseFilterValues(f store.CaseFilter) url.Values {
	v := url.Values{}
	if f.Direction != "" {
		v.Set("direction", f.Direction)
	}
	if f.Kind != "" {
		v.Set("kind", f.Kind)
	}
	if f.Query != "" {
		v.Set("q", f.Query)
	}
	if f.Status != "" {
		v.Set("status", f.Status)
	}
	if f.OwnerUserID > 0 {
		v.Set("owner", strconv.FormatInt(f.OwnerUserID, 10))
	}
	if f.Deadline != "" {
		v.Set("deadline", f.Deadline)
	}
	if f.Review {
		v.Set("review", "1")
	}
	if f.Archived != "" {
		v.Set("archived", f.Archived)
	}
	if f.OpenOnly {
		v.Set("open", "1")
	}
	if f.DeadlineFrom != "" {
		v.Set("from", f.DeadlineFrom)
	}
	if f.DeadlineTo != "" {
		v.Set("to", f.DeadlineTo)
	}
	if f.IncludeUndated {
		v.Set("undated", "1")
	}
	if f.OwnerOrgID > 0 {
		v.Set("owner_org", strconv.FormatInt(f.OwnerOrgID, 10))
	}
	if f.RecipientOrgID > 0 {
		v.Set("recipient_org", strconv.FormatInt(f.RecipientOrgID, 10))
	}
	if f.Waiting {
		v.Set("waiting", "1")
	}
	if f.Mine {
		v.Set("mine", "1")
	}
	if f.Consolidating {
		v.Set("consolidating", "1")
	}
	if f.SoonDays > 0 {
		v.Set("days", strconv.Itoa(f.SoonDays))
	}
	return v
}

// caseListURL builds a /cases URL carrying the filter.
func caseListURL(f store.CaseFilter) string {
	if q := caseFilterValues(f).Encode(); q != "" {
		return "/cases?" + q
	}
	return "/cases"
}

// isoDateOrEmpty keeps a list parameter only when it is a real
// calendar date in the stored form.
func isoDateOrEmpty(s string) string {
	s = strings.TrimSpace(s)
	if _, err := time.Parse("2006-01-02", s); err != nil {
		return ""
	}
	return s
}

// caseListPageURL is the same filtered list at one page. The page
// is not part of the filter: a saved filter stores conditions, and
// applying one starts at the first page of whatever matches now.
func caseListPageURL(f store.CaseFilter, page int) string {
	v := caseFilterValues(f)
	if page > 1 {
		v.Set("page", strconv.Itoa(page))
	}
	if q := v.Encode(); q != "" {
		return "/cases?" + q
	}
	return "/cases"
}

// caseListPageLink is one numbered page link; Number 0 is the gap
// mark between the pages around the current one and the ends.
type caseListPageLink struct {
	Number  int
	URL     string
	Current bool
}

// caseListPaging is what the list states and offers: the total, the
// rows shown, and first / previous / numbered / next / last links
// carrying every condition, dashboard link-only ones included.
type caseListPaging struct {
	store.CasePage
	Links    []caseListPageLink
	FirstURL string
	PrevURL  string
	NextURL  string
	LastURL  string
}

// makeCaseListPaging numbers the first and last page and the two
// pages either side of the current one — enough to walk five years
// without a hundred links under the table.
func makeCaseListPaging(f store.CaseFilter, p store.CasePage) caseListPaging {
	out := caseListPaging{CasePage: p}
	if p.Page > 1 {
		out.FirstURL = caseListPageURL(f, 1)
		out.PrevURL = caseListPageURL(f, p.Page-1)
	}
	if p.Page < p.Pages {
		out.NextURL = caseListPageURL(f, p.Page+1)
		out.LastURL = caseListPageURL(f, p.Pages)
	}
	shown := map[int]bool{1: true, p.Pages: true}
	for n := p.Page - 2; n <= p.Page+2; n++ {
		if n >= 1 && n <= p.Pages {
			shown[n] = true
		}
	}
	previous := 0
	for n := 1; n <= p.Pages; n++ {
		if !shown[n] {
			continue
		}
		if previous > 0 && n > previous+1 {
			out.Links = append(out.Links, caseListPageLink{})
		}
		out.Links = append(out.Links, caseListPageLink{
			Number: n, URL: caseListPageURL(f, n), Current: n == p.Page})
		previous = n
	}
	return out
}

// saveFilter handles POST /filters: store the submitted list
// conditions under a name, as a personal filter or shared with the
// user's organization (J-04).
func (srv *Server) saveFilter(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	user := currentUser(r)
	name := strings.TrimSpace(r.FormValue("name"))
	f := caseFilterFromValues(r.Form)
	if name == "" {
		// Bounce back to the same filtered list; the list page
		// shows the save form again. A name is required (S-01).
		http.Redirect(w, r, caseListURL(f), http.StatusSeeOther)
		return
	}
	if store.ValidateSearchQuery(f.Query) != nil {
		fail(w, http.StatusBadRequest, "検索語が長すぎます（500文字・8語まで）")
		return
	}
	params := caseFilterValues(f).Encode()
	if _, err := srv.store.CreateSavedFilter(user.ID, user.OrgID, name, params, r.FormValue("shared") != ""); err != nil {
		fail(w, http.StatusInternalServerError, "保存済みフィルタの保存に失敗しました")
		return
	}
	_ = srv.store.Audit(user.ID, "filter.save", "saved_filter", 0,
		fmt.Sprintf("保存済みフィルタ「%s」を保存", name))
	http.Redirect(w, r, caseListURL(f), http.StatusSeeOther)
}

// applyFilter handles GET /filters/{id}/apply: redirect to the case
// list with the filter's stored parameters. Filters the user may
// not use (another user's personal filter, another organization's
// shared filter) are a 404, as if they did not exist.
func (srv *Server) applyFilter(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正なフィルタIDです")
		return
	}
	user := currentUser(r)
	f, err := srv.store.GetSavedFilterForUser(id, user.ID, user.OrgID)
	if err != nil {
		fail(w, http.StatusNotFound, "保存済みフィルタが見つかりません")
		return
	}
	if vals, err := url.ParseQuery(f.Params); err != nil || store.ValidateSearchQuery(vals.Get("q")) != nil {
		fail(w, http.StatusBadRequest, "保存済みフィルタの検索語が長すぎます")
		return
	}
	if f.Params != "" {
		http.Redirect(w, r, "/cases?"+f.Params, http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/cases", http.StatusSeeOther)
}

// deleteFilter handles POST /filters/{id}/delete. Only the owner
// may delete a filter (store.DeleteSavedFilter enforces it).
func (srv *Server) deleteFilter(w http.ResponseWriter, r *http.Request) {
	if !confirmChecked(w, r, "保存済みフィルタを削除する") {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正なIDです")
		return
	}
	user := currentUser(r)
	if err := srv.store.DeleteSavedFilter(id, user.ID); err != nil {
		fail(w, http.StatusInternalServerError, "保存済みフィルタの削除に失敗しました")
		return
	}
	_ = srv.store.Audit(user.ID, "filter.delete", "saved_filter", id, "保存済みフィルタを削除")
	http.Redirect(w, r, "/cases", http.StatusSeeOther)
}
