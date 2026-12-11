package store

import (
	"fmt"
	"testing"

	"shokai/internal/model"
)

// Submitter-burden part C: a 差し戻し is the work most easily
// believed finished, so it leads the dashboard worklist even when
// earlier deadlines would push it past the section limit, and the
// counts describe the whole own-unit set.
func TestActionWaitingReturnedLeadAndCountsBeyondLimit(t *testing.T) {
	st := newTestStore(t)
	w := newDashboardWorld(t, st)
	const today = "2027-01-15"

	for i := 0; i < DashboardSectionLimit+2; i++ {
		w.mkCase(t, st, NewCase{Title: fmt.Sprintf("未提出・超過%02d", i),
			SenderOrgID: w.other, OwnerOrgID: w.other,
			Deadline: "2027-01-01", RecipientOrg: []int64{w.own}})
	}
	returnedOverdue := w.mkCase(t, st, NewCase{Title: "差し戻し・超過",
		SenderOrgID: w.other, OwnerOrgID: w.other,
		Deadline: "2027-01-10", RecipientOrg: []int64{w.own}})
	setRecipientStatus(t, st, returnedOverdue, w.own, model.RecipientReturned)
	returnedLater := w.mkCase(t, st, NewCase{Title: "差し戻し・先の期限",
		SenderOrgID: w.other, OwnerOrgID: w.other,
		Deadline: "2027-02-01", RecipientOrg: []int64{w.own}})
	setRecipientStatus(t, st, returnedLater, w.own, model.RecipientReturned)
	// Past the case deadline but not its exception deadline: the
	// row is chased by the latter, so it is not overdue here.
	excepted := w.mkCase(t, st, NewCase{Title: "例外期限あり",
		SenderOrgID: w.other, OwnerOrgID: w.other,
		Deadline: "2027-01-01", RecipientOrg: []int64{w.own}})
	rec := setRecipientStatus(t, st, excepted, w.own, model.RecipientDrafting)
	if err := st.SetRecipientDeadlineOverride(rec.ID, w.otherUser, "2027-01-20", "", "集計の都合"); err != nil {
		t.Fatal(err)
	}
	// Another unit's returned, overdue row is none of this unit's
	// business, in the rows or in the counts.
	theirs := w.mkCase(t, st, NewCase{Title: "他課の差し戻し",
		SenderOrgID: w.other, OwnerOrgID: w.other,
		Deadline: "2027-01-01", RecipientOrg: []int64{w.third}})
	setRecipientStatus(t, st, theirs, w.third, model.RecipientReturned)

	waiting, err := st.ListActionWaitingForDashboard(w.own, today)
	if err != nil {
		t.Fatal(err)
	}
	if waiting.Total != DashboardSectionLimit+5 || waiting.Returned != 2 ||
		waiting.Overdue != DashboardSectionLimit+3 {
		t.Errorf("counts = total %d returned %d overdue %d, want %d/2/%d",
			waiting.Total, waiting.Returned, waiting.Overdue,
			DashboardSectionLimit+5, DashboardSectionLimit+3)
	}
	if len(waiting.Items) != DashboardSectionLimit {
		t.Fatalf("rows = %d, want the section limit %d", len(waiting.Items), DashboardSectionLimit)
	}
	if waiting.Items[0].Case.ID != returnedOverdue || waiting.Items[1].Case.ID != returnedLater {
		t.Errorf("first rows = %d, %d; want the returned rows %d, %d in deadline order",
			waiting.Items[0].Case.ID, waiting.Items[1].Case.ID, returnedOverdue, returnedLater)
	}
	for _, item := range waiting.Items {
		if item.Case.ID == theirs || item.Recipient.OrgID != w.own {
			t.Errorf("another unit's row in the worklist: case %d org %d", item.Case.ID, item.Recipient.OrgID)
		}
	}
}

func TestActionWaitingCaseIDsOnlyOwnOpenWaitingRows(t *testing.T) {
	st := newTestStore(t)
	w := newDashboardWorld(t, st)

	waiting := w.mkCase(t, st, NewCase{Title: "対応待ち", SenderOrgID: w.other,
		OwnerOrgID: w.other, RecipientOrg: []int64{w.own}})
	answered := w.mkCase(t, st, NewCase{Title: "提出済み", SenderOrgID: w.other,
		OwnerOrgID: w.other, RecipientOrg: []int64{w.own}})
	setRecipientStatus(t, st, answered, w.own, model.RecipientAnswered)
	closed := w.mkCase(t, st, NewCase{Title: "締切済み", SenderOrgID: w.other,
		OwnerOrgID: w.other, Status: model.CaseClosed, RecipientOrg: []int64{w.own}})
	theirs := w.mkCase(t, st, NewCase{Title: "他課だけ", SenderOrgID: w.other,
		OwnerOrgID: w.other, RecipientOrg: []int64{w.third}})
	legacy := insertLegacyExternalOutgoing(t, st, NewCase{
		Title: "旧・外部宛て", SenderOrgID: w.other, OwnerOrgID: w.other,
		Status: model.CaseSent, RecipientOrg: []int64{w.own}})

	got, err := st.ActionWaitingCaseIDs(w.own,
		[]int64{waiting, waiting, answered, closed, theirs, legacy, 0, 999999})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[waiting] {
		t.Errorf("waiting case IDs = %v, want just %d", got, waiting)
	}
	if got, err := st.ActionWaitingCaseIDs(w.own, nil); err != nil || len(got) != 0 {
		t.Errorf("empty set = %v, %v", got, err)
	}
}
