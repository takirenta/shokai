package web

import (
	"net/http"
	"time"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Dashboard (S-02, as concretized by J-06): the post-login landing
// page. Its parts are fixed — そろそろ定期照会 / 自分の担当案件 / 確認待ち・承認手続き中 /
// 期限が近い・超過した案件 / 発照会の進捗要約 — with no free arrangement or
// additional widgets. Every part is fed by visibility-scoped store
// queries (dashboard.go in the store package), and every part links
// into the correspondingly filtered case list.

// deadlineItem wraps a case with its derived deadline state for the
// 期限 part: Days is negative when overdue. Overdue is a derived
// display state, never a stored status (D-02).
type deadlineItem struct {
	Case    model.Case
	Days    int  // days remaining; negative when overdue
	Overdue bool // when true, -Days is the number of days overdue
}

type periodicItem struct {
	store.PeriodicDue
	CanCreate bool
}
type dashboardData struct {
	Periodic    []periodicItem
	MyCases     []model.Case
	Pending     []store.PendingCase
	Deadlines   []deadlineItem
	Sent        []model.Case
	SoonDays    int
	MyFilterURL string // case list filtered to the user's own cases
	ReviewURL   string // case list filtered to approval-pending cases
	OverdueURL  string // case list filtered to overdue cases
	SoonURL     string // case list filtered to due-soon cases
}

func (srv *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	today, soonLimit := todayAndSoonLimit()
	todayDate, _ := time.Parse("2006-01-02", today)

	my, err := srv.store.ListMyCases(user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "担当案件の取得に失敗しました")
		return
	}
	pending, err := srv.store.ListPendingApprovals(user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "確認待ち・承認手続き中の案件の取得に失敗しました")
		return
	}
	deadlineCases, err := srv.store.ListDeadlineCases(user.OrgID, user.ID, soonLimit)
	if err != nil {
		fail(w, http.StatusInternalServerError, "期限案件の取得に失敗しました")
		return
	}
	sent, err := srv.store.ListSentProgress(user.OrgID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "発照会進捗の取得に失敗しました")
		return
	}

	due, err := srv.store.ListPeriodicDue(user.OrgID, todayDate)
	if err != nil {
		fail(w, http.StatusInternalServerError, "定期照会の取得に失敗しました")
		return
	}
	recipientOf, _ := srv.store.RecipientCaseIDs(user.OrgID)
	data := dashboardData{
		MyCases:     my,
		Pending:     pending,
		Sent:        sent,
		SoonDays:    deadlineSoonDays(),
		MyFilterURL: caseListURL(store.CaseFilter{OwnerUserID: user.ID}),
		ReviewURL:   caseListURL(store.CaseFilter{Review: true}),
		OverdueURL:  caseListURL(store.CaseFilter{Deadline: "overdue"}),
		SoonURL:     caseListURL(store.CaseFilter{Deadline: "soon"}),
	}
	for _, d := range due {
		data.Periodic = append(data.Periodic, periodicItem{d, duplicable(user, d.Case, recipientOf, false)})
	}
	for _, c := range deadlineCases {
		d, err := time.Parse("2006-01-02", c.EffectiveDeadline())
		if err != nil {
			continue
		}
		days := int(d.Sub(todayDate).Hours() / 24)
		data.Deadlines = append(data.Deadlines, deadlineItem{
			Case: c, Days: days, Overdue: days < 0,
		})
	}
	srv.render(w, r, "dashboard.html", "ダッシュボード", data)
}
