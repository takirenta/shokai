package store

import (
	"fmt"
	"testing"

	"shokai/internal/model"
)

// Dashboard work sections: open work only, totals beside the
// limited rows, and the own-unit worklist first. These tests pin
// the five-year failure mode — finished cases filling the landing
// page — shut.

type dashboardWorld struct {
	own, other, third, ext int64
	user, otherUser        int64
}

func newDashboardWorld(t *testing.T, st *Store) dashboardWorld {
	t.Helper()
	var w dashboardWorld
	var err error
	mk := func(name, code string) int64 {
		id, err := st.CreateOrganization(name, code)
		if err != nil {
			t.Fatalf("CreateOrganization(%s): %v", name, err)
		}
		return id
	}
	w.own, w.other, w.third = mk("自課", "own"), mk("他課", "other"), mk("第三課", "third")
	if w.ext, err = st.CreateOrganizationFull(model.Organization{Name: "外部機関", Code: "ext", Kind: model.OrgKindExternal, Active: true}); err != nil {
		t.Fatalf("CreateOrganizationFull(ext): %v", err)
	}
	if w.user, err = st.CreateUser(w.own, "自課 職員", "own@example.jp", model.RoleStaff, "x", false); err != nil {
		t.Fatal(err)
	}
	if w.otherUser, err = st.CreateUser(w.other, "他課 職員", "other@example.jp", model.RoleStaff, "x", false); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w dashboardWorld) mkCase(t *testing.T, st *Store, nc NewCase) int64 {
	t.Helper()
	if nc.Kind == "" {
		nc.Kind = model.CaseKindInternal
	}
	if nc.Status == "" {
		nc.Status = model.CaseSent
	}
	id, err := st.CreateCase(nc)
	if err != nil {
		t.Fatalf("CreateCase(%s): %v", nc.Title, err)
	}
	return id
}

func setRecipientStatus(t *testing.T, st *Store, caseID, orgID int64, status string) model.Recipient {
	t.Helper()
	recs, err := st.ListRecipients(caseID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.OrgID == orgID {
			if status != "" {
				if err := st.UpdateRecipientStatus(r.ID, status); err != nil {
					t.Fatal(err)
				}
				r.Status = status
			}
			return r
		}
	}
	t.Fatalf("case %d has no recipient org %d", caseID, orgID)
	return model.Recipient{}
}

func caseIDs(cases []model.Case) []int64 {
	out := make([]int64, len(cases))
	for i, c := range cases {
		out[i] = c.ID
	}
	return out
}

func containsID(ids []int64, want int64) bool {
	for _, id := range ids {
		if id == want {
			return true
		}
	}
	return false
}

func TestActionWaitingOwnUnitOnlyReturnedFirst(t *testing.T) {
	st := newTestStore(t)
	w := newDashboardWorld(t, st)

	// Incoming, chased by its internal deadline (earliest of all).
	incoming := w.mkCase(t, st, NewCase{Kind: model.CaseKindExternalIncoming, Title: "外部からの照会",
		SenderOrgID: w.ext, OwnerOrgID: w.other, Status: model.CaseInProgress,
		Deadline: "2027-02-01", InternalDeadline: "2027-01-05", RecipientOrg: []int64{w.own, w.third}})
	drafting := w.mkCase(t, st, NewCase{Title: "作成中", SenderOrgID: w.other, OwnerOrgID: w.other,
		Deadline: "2027-01-10", RecipientOrg: []int64{w.own}})
	setRecipientStatus(t, st, drafting, w.own, model.RecipientDrafting)
	// Unassigned and merely sent: the row nobody has picked up.
	unassigned := w.mkCase(t, st, NewCase{Title: "未担当", SenderOrgID: w.other, OwnerOrgID: w.other,
		Deadline: "2027-01-20", RecipientOrg: []int64{w.own}})
	returned := w.mkCase(t, st, NewCase{Title: "差し戻し・期限なし", SenderOrgID: w.other, OwnerOrgID: w.other,
		RecipientOrg: []int64{w.own}})
	rec := setRecipientStatus(t, st, returned, w.own, model.RecipientReturned)
	if err := st.AssignRecipientUser(rec.ID, w.user); err != nil {
		t.Fatal(err)
	}

	// None of these is own-unit work waiting to be done.
	draft := w.mkCase(t, st, NewCase{Title: "下書き", SenderOrgID: w.other, OwnerOrgID: w.other,
		Status: model.CaseDraft, Deadline: "2027-01-01", RecipientOrg: []int64{w.own}}) // not_sent, never issued
	closed := w.mkCase(t, st, NewCase{Title: "締切済み", SenderOrgID: w.other, OwnerOrgID: w.other,
		Status: model.CaseClosed, Deadline: "2027-01-01", RecipientOrg: []int64{w.own}})
	submitted := w.mkCase(t, st, NewCase{Kind: model.CaseKindExternalIncoming, Title: "提出済の受照会",
		SenderOrgID: w.ext, OwnerOrgID: w.other, Status: model.CaseAnswered,
		Deadline: "2027-01-01", RecipientOrg: []int64{w.own}})
	for _, status := range []string{model.RecipientAnswered, model.RecipientReviewing, model.RecipientDone} {
		id := w.mkCase(t, st, NewCase{Title: "提出後 " + status, SenderOrgID: w.other, OwnerOrgID: w.other,
			Deadline: "2027-01-01", RecipientOrg: []int64{w.own}})
		setRecipientStatus(t, st, id, w.own, status)
	}
	w.mkCase(t, st, NewCase{Title: "他課だけの仕事", SenderOrgID: w.other, OwnerOrgID: w.other,
		Deadline: "2027-01-01", RecipientOrg: []int64{w.third}})

	items, total, err := st.ListActionWaiting(w.own)
	if err != nil {
		t.Fatal(err)
	}
	// 差し戻し first even with no deadline, then the rest by effective deadline.
	want := []int64{returned, incoming, drafting, unassigned}
	if total != len(want) || len(items) != len(want) {
		t.Fatalf("waiting = %d rows, total %d, want %d", len(items), total, len(want))
	}
	for i, item := range items {
		if item.Case.ID != want[i] {
			t.Errorf("waiting[%d] = case %d (%s), want %d", i, item.Case.ID, item.Case.Title, want[i])
		}
		if item.Recipient.OrgID != w.own {
			t.Errorf("waiting[%d] recipient org = %d, want own unit", i, item.Recipient.OrgID)
		}
	}
	if items[3].Recipient.AssignedUserID != 0 {
		t.Error("the unassigned row should say so")
	}
	if items[0].Recipient.AssignedUserName == "" {
		t.Error("the assigned row should name its assignee")
	}
	for _, id := range []int64{draft, closed, submitted} {
		for _, item := range items {
			if item.Case.ID == id {
				t.Errorf("case %d must not be in 自部署の対応待ち", id)
			}
		}
	}

	// The case-list filter behind the section's link is the same set.
	listed, err := st.SearchCases(CaseFilter{Waiting: true}, w.own, w.user)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != len(want) {
		t.Fatalf("waiting filter = %v, want the dashboard set %v", caseIDs(listed), want)
	}
	for _, id := range want {
		if !containsID(caseIDs(listed), id) {
			t.Errorf("waiting filter missing case %d", id)
		}
	}
}

func TestDashboardExcludesTerminalAndSplitsDeadlines(t *testing.T) {
	st := newTestStore(t)
	w := newDashboardWorld(t, st)
	const today, limit = "2027-01-15", "2027-01-29" // today + 14 days

	overdue := w.mkCase(t, st, NewCase{Title: "超過", SenderOrgID: w.other, OwnerOrgID: w.other,
		Deadline: "2027-01-14", RecipientOrg: []int64{w.own}})
	overdueClosed := w.mkCase(t, st, NewCase{Title: "超過だが締切済み", SenderOrgID: w.own, OwnerOrgID: w.own,
		Status: model.CaseClosed, Deadline: "2026-12-01", RecipientOrg: []int64{w.other}})
	setRecipientStatus(t, st, overdueClosed, w.other, model.RecipientAnswered)
	answeredIncoming := w.mkCase(t, st, NewCase{Kind: model.CaseKindExternalIncoming, Title: "提出済の受照会",
		SenderOrgID: w.ext, OwnerOrgID: w.own, Status: model.CaseAnswered, OwnerUserID: w.user,
		Deadline: "2026-12-01", InternalDeadline: "2026-11-20", RecipientOrg: []int64{w.other}})
	setRecipientStatus(t, st, answeredIncoming, w.other, model.RecipientAnswered)
	dueToday := w.mkCase(t, st, NewCase{Title: "本日", SenderOrgID: w.other, OwnerOrgID: w.other,
		Deadline: today, RecipientOrg: []int64{w.own}})
	day14 := w.mkCase(t, st, NewCase{Title: "14日後", SenderOrgID: w.other, OwnerOrgID: w.other,
		Deadline: limit, RecipientOrg: []int64{w.own}})
	day15 := w.mkCase(t, st, NewCase{Title: "15日後", SenderOrgID: w.other, OwnerOrgID: w.other,
		Deadline: "2027-01-30", RecipientOrg: []int64{w.own}})

	od, odTotal, err := st.ListOverdueCases(w.own, w.user, today)
	if err != nil {
		t.Fatal(err)
	}
	if odTotal != 1 || len(od) != 1 || od[0].ID != overdue {
		t.Errorf("overdue = %v (total %d), want just the open overdue case", caseIDs(od), odTotal)
	}
	up, upTotal, err := st.ListUpcomingCases(w.own, w.user, today, limit)
	if err != nil {
		t.Fatal(err)
	}
	if upTotal != 2 || len(up) != 2 || up[0].ID != dueToday || up[1].ID != day14 {
		t.Errorf("upcoming = %v (total %d), want today and day 14 in order", caseIDs(up), upTotal)
	}
	if containsID(caseIDs(up), day15) {
		t.Error("day 15 is not 今後14日")
	}

	// 確認待ち: an open case with a submission, and an incoming case
	// in 承認手続き中. The closed and submitted cases above keep their
	// answered rows as the record and must not appear.
	confirm := w.mkCase(t, st, NewCase{Title: "確認待ち", SenderOrgID: w.own, OwnerOrgID: w.own,
		Deadline: "2027-03-01", RecipientOrg: []int64{w.other, w.third}})
	setRecipientStatus(t, st, confirm, w.other, model.RecipientAnswered)
	setRecipientStatus(t, st, confirm, w.third, model.RecipientReviewing)
	inReview := w.mkCase(t, st, NewCase{Kind: model.CaseKindExternalIncoming, Title: "承認手続き中",
		SenderOrgID: w.ext, OwnerOrgID: w.own, Status: model.CaseInReview,
		Deadline: "2027-03-01", RecipientOrg: []int64{w.other}})
	setRecipientStatus(t, st, inReview, w.other, model.RecipientDone)

	pending, pendingTotal, err := st.ListPendingApprovals(w.own, w.user)
	if err != nil {
		t.Fatal(err)
	}
	if pendingTotal != 2 || len(pending) != 2 {
		t.Fatalf("pending = %d rows (total %d), want 2", len(pending), pendingTotal)
	}
	for _, p := range pending {
		if p.Case.ID == overdueClosed || p.Case.ID == answeredIncoming {
			t.Errorf("terminal case %d (%s) still in 確認待ち", p.Case.ID, p.Case.Title)
		}
		if p.Case.ID == confirm && p.Pending != 2 {
			t.Errorf("confirmation count = %d, want 2 (answered + reviewing)", p.Pending)
		}
	}
	// The review filter agrees.
	review, err := st.SearchCases(CaseFilter{Review: true}, w.own, w.user)
	if err != nil {
		t.Fatal(err)
	}
	if len(review) != 2 {
		t.Errorf("review filter = %v, want the same 2", caseIDs(review))
	}

	// 自分の担当案件 and 取りまとめ progress drop terminal cases too.
	mineOpen := w.mkCase(t, st, NewCase{Title: "担当・未完了", SenderOrgID: w.own, OwnerOrgID: w.own,
		OwnerUserID: w.user, RecipientOrg: []int64{w.other}})
	assigned := w.mkCase(t, st, NewCase{Title: "割当・未完了", SenderOrgID: w.other, OwnerOrgID: w.other,
		RecipientOrg: []int64{w.own}})
	rec := setRecipientStatus(t, st, assigned, w.own, "")
	if err := st.AssignRecipientUser(rec.ID, w.user); err != nil {
		t.Fatal(err)
	}
	draft := w.mkCase(t, st, NewCase{Title: "自課の下書き", SenderOrgID: w.own, OwnerOrgID: w.own,
		Status: model.CaseDraft, RecipientOrg: []int64{w.other}})

	my, myTotal, err := st.ListMyCases(w.own, w.user)
	if err != nil {
		t.Fatal(err)
	}
	if myTotal != 2 || !containsID(caseIDs(my), mineOpen) || !containsID(caseIDs(my), assigned) {
		t.Errorf("my cases = %v (total %d), want the owned and assigned open cases", caseIDs(my), myTotal)
	}
	sent, sentTotal, err := st.ListSentProgress(w.own)
	if err != nil {
		t.Fatal(err)
	}
	if containsID(caseIDs(sent), overdueClosed) || containsID(caseIDs(sent), answeredIncoming) {
		t.Errorf("progress summary still holds terminal cases: %v", caseIDs(sent))
	}
	if !containsID(caseIDs(sent), draft) || !containsID(caseIDs(sent), confirm) {
		t.Errorf("progress summary = %v, want drafts and open cases kept", caseIDs(sent))
	}
	if sentTotal != len(sent) {
		t.Errorf("sent total %d != rows %d below the limit", sentTotal, len(sent))
	}
	for _, f := range []CaseFilter{{Mine: true}, {Consolidating: true}} {
		listed, err := st.SearchCases(f, w.own, w.user)
		if err != nil {
			t.Fatal(err)
		}
		if containsID(caseIDs(listed), overdueClosed) || containsID(caseIDs(listed), answeredIncoming) {
			t.Errorf("filter %+v holds terminal cases: %v", f, caseIDs(listed))
		}
	}
}

func TestDashboardTotalsBeyondTheLimit(t *testing.T) {
	st := newTestStore(t)
	w := newDashboardWorld(t, st)
	for i := 0; i < DashboardSectionLimit+3; i++ {
		w.mkCase(t, st, NewCase{Title: fmt.Sprintf("超過%02d", i), SenderOrgID: w.other, OwnerOrgID: w.other,
			Deadline: "2027-01-01", RecipientOrg: []int64{w.own}})
	}
	waiting, waitingTotal, err := st.ListActionWaiting(w.own)
	if err != nil {
		t.Fatal(err)
	}
	overdue, overdueTotal, err := st.ListOverdueCases(w.own, w.user, "2027-01-15")
	if err != nil {
		t.Fatal(err)
	}
	want := DashboardSectionLimit + 3
	if len(waiting) != DashboardSectionLimit || waitingTotal != want {
		t.Errorf("waiting = %d rows, total %d, want %d of %d", len(waiting), waitingTotal, DashboardSectionLimit, want)
	}
	if len(overdue) != DashboardSectionLimit || overdueTotal != want {
		t.Errorf("overdue = %d rows, total %d, want %d of %d", len(overdue), overdueTotal, DashboardSectionLimit, want)
	}
}

func TestProgressBreakdownAndReviewingNumerator(t *testing.T) {
	st := newTestStore(t)
	w := newDashboardWorld(t, st)
	statuses := []string{model.RecipientNotSent, model.RecipientSent, model.RecipientDrafting,
		model.RecipientAnswered, model.RecipientReviewing, model.RecipientReturned, model.RecipientDone}
	var orgs []int64
	for i := range statuses {
		id, err := st.CreateOrganization(fmt.Sprintf("担当課%d", i), fmt.Sprintf("unit%d", i))
		if err != nil {
			t.Fatal(err)
		}
		orgs = append(orgs, id)
	}
	caseID := w.mkCase(t, st, NewCase{Title: "進捗", SenderOrgID: w.own, OwnerOrgID: w.own, RecipientOrg: orgs})
	for i, status := range statuses {
		setRecipientStatus(t, st, caseID, orgs[i], status)
	}
	c, err := st.GetCase(caseID)
	if err != nil {
		t.Fatal(err)
	}
	if c.RecipientTotal != 7 || c.ProgressUnsubmitted != 3 || c.ProgressSubmitted != 1 ||
		c.ProgressReviewing != 1 || c.ProgressReturned != 1 || c.ProgressCompleted != 1 {
		t.Fatalf("buckets = total %d, 未提出%d 提出済み%d 確認中%d 差し戻し%d 完了%d",
			c.RecipientTotal, c.ProgressUnsubmitted, c.ProgressSubmitted,
			c.ProgressReviewing, c.ProgressReturned, c.ProgressCompleted)
	}
	if c.RecipientDone != 3 {
		t.Errorf("progress numerator = %d, want 3 (answered + reviewing + done)", c.RecipientDone)
	}
	if got, want := c.ProgressBreakdown(), "未提出3・提出済み1・確認中1・差し戻し1・完了1"; got != want {
		t.Errorf("ProgressBreakdown = %q, want %q", got, want)
	}

	// Starting to check a submission must not move the bar backwards.
	setRecipientStatus(t, st, caseID, orgs[3], model.RecipientReviewing)
	c, _ = st.GetCase(caseID)
	if c.RecipientDone != 3 || c.ProgressSubmitted != 0 || c.ProgressReviewing != 2 {
		t.Errorf("after answered->reviewing: numerator %d, 提出済み%d 確認中%d, want 3/0/2",
			c.RecipientDone, c.ProgressSubmitted, c.ProgressReviewing)
	}
	if got, want := c.ProgressBreakdown(), "未提出3・確認中2・差し戻し1・完了1"; got != want {
		t.Errorf("zero buckets omitted: %q, want %q", got, want)
	}

	// Every case-list query carries the buckets, not just GetCase.
	listed, err := st.SearchCases(CaseFilter{Consolidating: true}, w.own, w.user)
	if err != nil || len(listed) != 1 || listed[0].ProgressReviewing != 2 {
		t.Errorf("list query buckets = %+v, %v", listed, err)
	}
}
