package web

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
)

func TestDashboardWaitingFirstAndTerminalGone(t *testing.T) {
	f := newWebFixture(t)
	st := f.store
	admin, _ := st.GetUserByLoginID(f.adminEmail)
	responder, _ := st.GetUserByLoginID(f.responderEmail)
	own, other := admin.OrgID, responder.OrgID
	day := func(n int) string { return time.Now().AddDate(0, 0, n).Format("2006-01-02") }
	mk := func(nc store.NewCase) int64 {
		nc.Kind = model.CaseKindInternal
		if nc.Status == "" {
			nc.Status = model.CaseSent
		}
		id, err := st.CreateCase(nc)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	waiting := mk(store.NewCase{Title: "自課が未提出の照会", SenderOrgID: other, OwnerOrgID: other,
		Deadline: day(3), RecipientOrg: []int64{own}})
	recs, _ := st.ListRecipients(waiting)
	mk(store.NewCase{Title: "期限を過ぎた照会", SenderOrgID: other, OwnerOrgID: other,
		Deadline: day(-2), RecipientOrg: []int64{own}})
	closed := mk(store.NewCase{Title: "五年前の締切済み案件", SenderOrgID: own, OwnerOrgID: own,
		Status: model.CaseClosed, OwnerUserID: admin.ID, Deadline: day(-1800), RecipientOrg: []int64{other}})
	closedRecs, _ := st.ListRecipients(closed)
	_ = st.UpdateRecipientStatus(closedRecs[0].ID, model.RecipientAnswered)
	// Progress with a submission under review: the bar must not
	// have moved backwards, and the breakdown says why.
	progress := mk(store.NewCase{Title: "確認中の取りまとめ", SenderOrgID: own, OwnerOrgID: own,
		Deadline: day(30), RecipientOrg: []int64{other}})
	progressRecs, _ := st.ListRecipients(progress)
	_ = st.UpdateRecipientStatus(progressRecs[0].ID, model.RecipientReviewing)

	client := f.login(t, f.adminEmail)
	_, body := get(t, client, f.base+"/dashboard")
	order := []string{"自部署の対応待ち", "期限超過", "今後14日", "確認待ち・承認手続き中", "そろそろ定期照会", "自分の担当案件", "取りまとめ案件の進捗要約"}
	last := -1
	for _, section := range order {
		i := strings.Index(body, section)
		if i < 0 {
			t.Fatalf("dashboard missing section %s", section)
		}
		if i < last {
			t.Errorf("section %s out of order", section)
		}
		last = i
	}
	answer := "/cases/" + itoa(waiting) + "/recipients/" + itoa(recs[0].ID) + "/answer"
	for _, want := range []string{
		"自部署の対応待ち（2件）", `href="` + answer + `"`, "未担当",
		"期限超過（1件）", "今後14日（1件）", "確認中1", "1 / 1 件（対象分。全1件）（100%）",
		"/cases?waiting=1", "/cases?days=14&amp;deadline=soon",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard missing %q", want)
		}
	}
	if strings.Contains(body, "五年前の締切済み案件") {
		t.Error("a closed case is still on the dashboard")
	}

	// A viewer of the unit sees the worklist, linked to the case
	// rather than to a submission form they cannot use.
	hash, _ := auth.HashPassword(testPassword)
	if _, err := st.CreateUser(own, "閲覧者", "viewer@a.example.jp", model.RoleViewer, hash, false); err != nil {
		t.Fatal(err)
	}
	_, body = get(t, f.login(t, "viewer@a.example.jp"), f.base+"/dashboard")
	if !strings.Contains(body, "自課が未提出の照会") {
		t.Error("viewer does not see 自部署の対応待ち")
	}
	if strings.Contains(body, answer) {
		t.Error("viewer is linked to the submission form")
	}
}

func TestDashboardTruncationSaysTheTotal(t *testing.T) {
	f := newWebFixture(t)
	admin, _ := f.store.GetUserByLoginID(f.adminEmail)
	responder, _ := f.store.GetUserByLoginID(f.responderEmail)
	for i := 0; i < store.DashboardSectionLimit+2; i++ {
		if _, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal,
			Title: fmt.Sprintf("対応待ち%02d", i), SenderOrgID: responder.OrgID, OwnerOrgID: responder.OrgID,
			Status: model.CaseSent, RecipientOrg: []int64{admin.OrgID}}); err != nil {
			t.Fatal(err)
		}
	}
	_, body := get(t, f.login(t, f.adminEmail), f.base+"/dashboard")
	want := fmt.Sprintf("全%d件中%d件を表示しています", store.DashboardSectionLimit+2, store.DashboardSectionLimit)
	if !strings.Contains(body, want) || !strings.Contains(body, "/cases?waiting=1") {
		t.Errorf("dashboard truncates silently; want %q with the list link", want)
	}
	// The linked list is the same set, all of it.
	_, body = get(t, f.login(t, f.adminEmail), f.base+"/cases?waiting=1")
	if !strings.Contains(body, "対応待ち00") || !strings.Contains(body, fmt.Sprintf("対応待ち%02d", store.DashboardSectionLimit+1)) {
		t.Error("waiting list does not hold every waiting case")
	}
	if strings.Contains(body, "B市宛の照会") {
		t.Error("waiting list holds a case the unit does not have to act on")
	}
}
