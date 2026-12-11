package web

import (
	"net/http"
	"time"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Dashboard (S-02, as concretized by J-06): the post-login landing
// page. Its parts are fixed — 自部署の対応待ち / 期限超過 / 今後14日 /
// 確認待ち・承認手続き中 / そろそろ定期照会 / 自分の担当案件 / 取りまとめ案件の
// 進捗要約 — with no free arrangement or additional widgets.
//
// The order is the point. The first thing on the page is what the
// user's own unit still has to submit, unassigned rows included,
// 差し戻し first and apart, each row carrying an explicit
// 提出を記録 action to its submission / answer page; overdue
// and the next 14 days are separate sections, so old misses never
// bury next week's deadlines. Work sections exclude terminal cases
// (store/dashboard.go), every section shows its total, and a
// truncated section says 全N件中M件 and links to the same set in the
// case list. Periodic prompts keep their place below the urgent
// work.

// deadlineItem wraps a case with its derived deadline state for the
// 期限 parts: Days is negative when overdue. Overdue is a derived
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

// waitingItem is one 自部署の対応待ち row with what its table needs
// beyond the store row: whether its chasing date has passed, and
// whether this user may record a submission at all (a viewer sees
// the worklist, linked to the case, with no 提出を記録 action).
type waitingItem struct {
	store.ActionItem
	Overdue bool
	CanWork bool
}

type dashboardData struct {
	Returned       []waitingItem // 差し戻し, shown first and apart
	Waiting        []waitingItem // the rest of 自部署の対応待ち
	WaitingShown   int           // len(Returned) + len(Waiting)
	WaitingTotal   int
	ReturnedTotal  int // over the whole set, not just the rows shown
	WaitingOverdue int
	Overdue        []deadlineItem
	OverdueTotal   int
	Upcoming       []deadlineItem
	UpcomingTotal  int
	UpcomingDays   int
	Pending        []store.PendingCase
	PendingTotal   int
	Periodic       []periodicItem
	MyCases        []model.Case
	MyCasesTotal   int
	Sent           []model.Case
	SentTotal      int
	WaitingURL     string // case list filtered to 自部署の対応待ち
	OverdueURL     string // case list filtered to overdue cases
	UpcomingURL    string // case list filtered to the next 14 days
	ReviewURL      string // case list filtered to approval-pending cases
	MyFilterURL    string // case list filtered to the user's open cases
	SentURL        string // case list filtered to open consolidated cases
}

func (srv *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	today, _ := todayAndSoonLimit()
	todayDate, _ := time.Parse("2006-01-02", today)
	upcomingLimit := todayDate.AddDate(0, 0, store.DashboardUpcomingDays).Format("2006-01-02")

	waiting, err := srv.store.ListActionWaitingForDashboard(user.OrgID, today)
	if err != nil {
		fail(w, http.StatusInternalServerError, "自部署の対応待ちの取得に失敗しました")
		return
	}
	overdue, overdueTotal, err := srv.store.ListOverdueCases(user.OrgID, user.ID, today)
	if err != nil {
		fail(w, http.StatusInternalServerError, "期限超過案件の取得に失敗しました")
		return
	}
	upcoming, upcomingTotal, err := srv.store.ListUpcomingCases(user.OrgID, user.ID, today, upcomingLimit)
	if err != nil {
		fail(w, http.StatusInternalServerError, "期限が近い案件の取得に失敗しました")
		return
	}
	pending, pendingTotal, err := srv.store.ListPendingApprovals(user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "確認待ち・承認手続き中の案件の取得に失敗しました")
		return
	}
	due, err := srv.store.ListPeriodicDue(user.OrgID, todayDate)
	if err != nil {
		fail(w, http.StatusInternalServerError, "定期照会の取得に失敗しました")
		return
	}
	my, myTotal, err := srv.store.ListMyCases(user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "担当案件の取得に失敗しました")
		return
	}
	sent, sentTotal, err := srv.store.ListSentProgress(user.OrgID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "取りまとめ案件の進捗の取得に失敗しました")
		return
	}

	data := dashboardData{
		WaitingTotal: waiting.Total, ReturnedTotal: waiting.Returned,
		WaitingOverdue: waiting.Overdue,
		OverdueTotal:   overdueTotal, UpcomingTotal: upcomingTotal,
		UpcomingDays: store.DashboardUpcomingDays,
		Pending:      pending, PendingTotal: pendingTotal,
		MyCases: my, MyCasesTotal: myTotal,
		Sent: sent, SentTotal: sentTotal,
		WaitingURL:  caseListURL(store.CaseFilter{Waiting: true}),
		OverdueURL:  caseListURL(store.CaseFilter{Deadline: "overdue"}),
		UpcomingURL: caseListURL(store.CaseFilter{Deadline: "soon", SoonDays: store.DashboardUpcomingDays}),
		ReviewURL:   caseListURL(store.CaseFilter{Review: true}),
		MyFilterURL: caseListURL(store.CaseFilter{Mine: true}),
		SentURL:     caseListURL(store.CaseFilter{Consolidating: true}),
	}
	// The store already puts 差し戻し first; the page keeps them in
	// their own table so a sent-back submission cannot be skimmed
	// past as one more unsubmitted row.
	canWork := model.EffectiveRole(user.Role) != model.RoleViewer
	for _, item := range waiting.Items {
		deadline := item.Case.EffectiveDeadline()
		if item.Recipient.DeadlineOverride != "" {
			deadline = item.Recipient.DeadlineOverride
		}
		row := waitingItem{ActionItem: item, CanWork: canWork,
			Overdue: deadline != "" && deadline < today}
		if item.Recipient.Status == model.RecipientReturned {
			data.Returned = append(data.Returned, row)
		} else {
			data.Waiting = append(data.Waiting, row)
		}
	}
	data.WaitingShown = len(data.Returned) + len(data.Waiting)
	for _, d := range due {
		// A legacy external-outgoing series gets no next edition,
		// so it is not prompted here; the case itself stays in the
		// list, board and progress sections.
		if d.Case.Kind == model.CaseKindExternalOutgoing {
			continue
		}
		data.Periodic = append(data.Periodic, periodicItem{d, duplicable(user, d.Case)})
	}
	deadlineItems := func(cases []model.Case) []deadlineItem {
		var out []deadlineItem
		for _, c := range cases {
			d, err := time.Parse("2006-01-02", c.EffectiveDeadline())
			if err != nil {
				continue
			}
			days := int(d.Sub(todayDate).Hours() / 24)
			out = append(out, deadlineItem{Case: c, Days: days, Overdue: days < 0})
		}
		return out
	}
	data.Overdue = deadlineItems(overdue)
	data.Upcoming = deadlineItems(upcoming)
	srv.render(w, r, "dashboard.html", "ダッシュボード", data)
}
