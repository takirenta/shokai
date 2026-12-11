package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
)

// Submitter-burden part C: the dashboard puts 差し戻し first and
// apart with an explicit 提出を記録 action, and a notification that
// asks for a submission opens the own submission screen — only
// while there is still one to record.

func partCCase(t *testing.T, f webFixture, title string, sender, recipient int64, deadline, status string) (int64, model.Recipient) {
	t.Helper()
	id, err := f.store.CreateCase(store.NewCase{Kind: model.CaseKindInternal, Title: title,
		SenderOrgID: sender, OwnerOrgID: sender, Status: model.CaseSent,
		Deadline: deadline, RecipientOrg: []int64{recipient}})
	if err != nil {
		t.Fatal(err)
	}
	recs, err := f.store.ListRecipients(id)
	if err != nil || len(recs) != 1 {
		t.Fatalf("recipients of %d = %v, %v", id, recs, err)
	}
	if status != "" {
		if err := f.store.UpdateRecipientStatus(recs[0].ID, status); err != nil {
			t.Fatal(err)
		}
		recs[0].Status = status
	}
	return id, recs[0]
}

func TestDashboardReturnedApartWithRecordAction(t *testing.T) {
	f := newWebFixture(t)
	admin, _ := f.store.GetUserByLoginID(f.adminEmail)
	responder, _ := f.store.GetUserByLoginID(f.responderEmail)
	day := func(n int) string { return time.Now().AddDate(0, 0, n).Format("2006-01-02") }

	returned, returnedRec := partCCase(t, f, "差し戻された照会", responder.OrgID, admin.OrgID,
		day(10), model.RecipientReturned)
	overdue, overdueRec := partCCase(t, f, "期限を過ぎた未提出", responder.OrgID, admin.OrgID,
		day(-3), "")
	partCCase(t, f, "先の期限の未提出", responder.OrgID, admin.OrgID, day(20), "")

	_, body := get(t, f.login(t, f.adminEmail), f.base+"/dashboard")
	for _, want := range []string{
		"自部署の対応待ち（3件）", "差し戻し 1件", "うち期限超過 1件",
		"差し戻し — 再提出の記録が必要です（1件）", "その他の対応待ち",
		fmt.Sprintf(`<a class="btn small" href="/cases/%d/recipients/%d/answer">提出を記録</a>`, returned, returnedRec.ID),
		fmt.Sprintf(`<a class="btn small" href="/cases/%d/recipients/%d/answer">提出を記録</a>`, overdue, overdueRec.ID),
		day(10), day(-3), // each row still says its deadline
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard missing %q", want)
		}
	}
	// Returned first, in its own table, before the earlier deadline.
	if i, j := strings.Index(body, "差し戻された照会"), strings.Index(body, "期限を過ぎた未提出"); i < 0 || j < 0 || i > j {
		t.Errorf("returned row at %d, overdue unsubmitted at %d; want returned first", i, j)
	}
	if i, j := strings.Index(body, "その他の対応待ち"), strings.Index(body, "期限を過ぎた未提出"); i < 0 || i > j {
		t.Error("the rest of the worklist is not separated below the returned table")
	}

	// A viewer of the unit sees the same worklist and counts, with
	// no action they cannot take.
	hash, _ := auth.HashPassword(testPassword)
	if _, err := f.store.CreateUser(admin.OrgID, "閲覧者", "partc-viewer@a.example.jp", model.RoleViewer, hash, false); err != nil {
		t.Fatal(err)
	}
	_, body = get(t, f.login(t, "partc-viewer@a.example.jp"), f.base+"/dashboard")
	if !strings.Contains(body, "差し戻し — 再提出の記録が必要です（1件）") {
		t.Error("viewer does not see the returned table")
	}
	if strings.Contains(body, "提出を記録</a>") || strings.Contains(body, "/answer") {
		t.Error("viewer is offered a submission action")
	}
}

func partCNotify(t *testing.T, f webFixture, userID, caseID int64, kind, body string) int64 {
	t.Helper()
	if err := f.store.NotifyUsers([]int64{userID}, caseID, kind, body); err != nil {
		t.Fatal(err)
	}
	items, err := f.store.ListNotifications(userID, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range items {
		if n.Body == body {
			return n.ID
		}
	}
	t.Fatalf("notification %q was not stored", body)
	return 0
}

// partCOpen posts the click-through without following the redirect,
// so the destination itself is what is asserted.
func partCOpen(t *testing.T, f webFixture, client *http.Client, notificationID int64) (int, string) {
	t.Helper()
	_, page := get(t, client, f.base+"/notifications")
	m := csrfFieldRe.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("notifications page has no csrf_token")
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	defer func() { client.CheckRedirect = nil }()
	resp, err := client.PostForm(fmt.Sprintf("%s/notifications/%d/open", f.base, notificationID),
		url.Values{"csrf_token": {m[1]}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("Location")
}

func TestNotificationDestinations(t *testing.T) {
	f := newWebFixture(t)
	admin, _ := f.store.GetUserByLoginID(f.adminEmail)         // org A, consolidating
	responder, _ := f.store.GetUserByLoginID(f.responderEmail) // org B, assignee

	returned, _ := partCCase(t, f, "差し戻しの案件", admin.OrgID, responder.OrgID, "", model.RecipientReturned)
	stale, staleRec := partCCase(t, f, "もう提出した案件", admin.OrgID, responder.OrgID, "", model.RecipientReturned)

	client := f.login(t, f.responderEmail)
	submit := func(caseID int64) string { return fmt.Sprintf("/cases/%d/submit", caseID) }
	detail := func(caseID int64) string { return fmt.Sprintf("/cases/%d", caseID) }

	// Issued / added / sent back, row still waiting: the own
	// submission screen. The page says so before the click, too.
	sentID := partCNotify(t, f, responder.ID, f.visibleCaseID, model.NotifyCaseSent, "発出の通知")
	addedID := partCNotify(t, f, responder.ID, f.visibleCaseID, model.NotifyRecipientAdded, "追加の通知")
	returnedID := partCNotify(t, f, responder.ID, returned, model.NotifyAnswerReturned, "差し戻しの通知")
	_, page := get(t, client, f.base+"/notifications")
	if !strings.Contains(page, ">提出を記録</button>") ||
		!strings.Contains(page, `<span class="badge returned">差し戻し</span>`) {
		t.Error("notifications page does not name the submission action / returned badge")
	}
	// Viewing the page marks nothing read.
	if n, err := f.store.GetNotification(responder.ID, sentID); err != nil || n.IsRead {
		t.Errorf("viewing marked a notification read: %+v, %v", n, err)
	}
	for _, tc := range []struct {
		id   int64
		want string
	}{
		{sentID, submit(f.visibleCaseID)},
		{addedID, submit(f.visibleCaseID)},
		{returnedID, submit(returned)},
	} {
		if status, loc := partCOpen(t, f, client, tc.id); status != http.StatusSeeOther || loc != tc.want {
			t.Errorf("open %d = %d %q, want 303 %q", tc.id, status, loc, tc.want)
		}
	}
	// Opening marked it read, and the read row still links to the
	// submission screen while the row waits.
	if n, err := f.store.GetNotification(responder.ID, returnedID); err != nil || !n.IsRead {
		t.Errorf("opened notification not read: %+v, %v", n, err)
	}
	_, page = get(t, client, f.base+"/notifications")
	if !strings.Contains(page, fmt.Sprintf(`href="%s">提出を記録</a>`, submit(returned))) {
		t.Error("read returned notification does not link to the submission screen")
	}

	// Everything else is read on the case page, even while the
	// reader's row is waiting.
	for _, kind := range []string{model.NotifyComment, model.NotifyThreadComment,
		model.NotifyAnswerSubmitted, model.NotifyRecipientDone, model.NotifyDeadlineReminder,
		model.NotifyExtensionAsked, model.NotifyExtensionDecided, model.NotifyCommonNotice, model.NotifyTemplateUpdated,
		model.NotifyCaseCancelled, model.NotifyRecipientExcepted, model.NotifyProxySubmission,
		model.NotifyAssignmentChanged} {
		id := partCNotify(t, f, responder.ID, f.visibleCaseID, kind, "案件で読む通知 "+kind)
		if status, loc := partCOpen(t, f, client, id); status != http.StatusSeeOther || loc != detail(f.visibleCaseID) {
			t.Errorf("open %s = %d %q, want the case page", kind, status, loc)
		}
	}

	// Opened late: the submission was recorded meanwhile, so the
	// returned notice goes to the case, not a form with nothing to do.
	staleID := partCNotify(t, f, responder.ID, stale, model.NotifyAnswerReturned, "古い差し戻しの通知")
	if err := f.store.UpdateRecipientStatus(staleRec.ID, model.RecipientAnswered); err != nil {
		t.Fatal(err)
	}
	if _, loc := partCOpen(t, f, client, staleID); loc != detail(stale) {
		t.Errorf("stale returned notification -> %q, want %q", loc, detail(stale))
	}

	// The consolidating unit is not an assignee: its submission
	// event (however it got one) stays on the case page.
	ownerID := partCNotify(t, f, admin.ID, f.visibleCaseID, model.NotifyCaseSent, "取りまとめ側の通知")
	if _, loc := partCOpen(t, f, f.login(t, f.adminEmail), ownerID); loc != detail(f.visibleCaseID) {
		t.Errorf("consolidating unit -> %q, want %q", loc, detail(f.visibleCaseID))
	}

	// Privacy: somebody else's notification is a 404, and a case
	// the unit is not involved in never becomes a notification.
	if status, _ := partCOpen(t, f, client, ownerID); status != http.StatusNotFound {
		t.Errorf("another user's notification = %d, want 404", status)
	}
	if err := f.store.NotifyUsers([]int64{responder.ID}, f.hiddenCaseID, model.NotifyCaseSent, "見えない案件の通知"); err != nil {
		t.Fatal(err)
	}
	_, page = get(t, client, f.base+"/notifications")
	if strings.Contains(page, "見えない案件の通知") || strings.Contains(page, "C団体宛の照会") {
		t.Error("a hidden case surfaced in notifications")
	}
}

func TestNotificationViewerGoesToCase(t *testing.T) {
	f := newWebFixture(t)
	responder, _ := f.store.GetUserByLoginID(f.responderEmail)
	hash, _ := auth.HashPassword(testPassword)
	userID, err := f.store.CreateUser(responder.OrgID, "元担当者", "partc-exstaff@b.example.jp", model.RoleStaff, hash, false)
	if err != nil {
		t.Fatal(err)
	}
	id := partCNotify(t, f, userID, f.visibleCaseID, model.NotifyCaseSent, "閲覧者になる前の通知")
	if err := f.store.UpdateUserProfile(userID, responder.OrgID, "元担当者", "partc-exstaff@b.example.jp", model.RoleViewer); err != nil {
		t.Fatal(err)
	}
	client := f.login(t, "partc-exstaff@b.example.jp")
	if _, loc := partCOpen(t, f, client, id); loc != fmt.Sprintf("/cases/%d", f.visibleCaseID) {
		t.Errorf("viewer -> %q, want the case page", loc)
	}
}
