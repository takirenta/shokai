package web

import (
	"fmt"
	"net/http"

	"shokai/internal/model"
)

// In-app notifications (requirement N-01).
//
// The event → recipients mapping is FIXED (N-01 as amended
// 2026-12-10): there is no settings screen and no per-user
// configuration. The mapping implemented here:
//
//   照会の発出 (case_sent)
//       → each recipient organization's workers
//   回答の提出 (answer_submitted)
//       → the sender organization's workers + the case owner
//   差し戻し (answer_returned) / 確認完了 (recipient_done)
//       → that recipient organization's workers
//   案件コメント投稿 (comment)
//       → the case owner + the sender organization's workers
//         + the case's watchers (C-09)
//   質疑スレッド投稿 (thread_comment)
//       → the sender organization's workers + that recipient
//         organization's workers. Watchers are NOT notified about
//         threads: a thread is visible only to its two
//         organizations (M-02), and notifying a third-organization
//         watcher would leak the thread's existence.
//
// "Organization workers" means the organization's non-disabled
// users in the working roles — 管理者・発照会担当・回答者 (viewer is
// read-only and never a target); see store.OrgWorkerIDs.
//
// Common rules for every event:
//   * the acting user never notifies themselves;
//   * a user reached through several sets gets ONE notification
//     (notifyUsers dedupes);
//   * notification creation is best-effort — a failure is logged
//     to the server log and never fails the underlying operation.
//
// All creation goes through notifyUsers below, which is the single
// call site of store.NotifyUsers: future events plug in by adding
// one fan-out helper here, not by touching the store.

// notifyUsers is the centralized creation point for N-01. It
// dedupes ids, drops the actor and invalid IDs, and stores one
// notification per remaining user.
func (srv *Server) notifyUsers(ids []int64, caseID int64, kind, body string, actorID int64) {
	seen := map[int64]bool{}
	var targets []int64
	for _, id := range ids {
		if id <= 0 || id == actorID || seen[id] {
			continue
		}
		seen[id] = true
		targets = append(targets, id)
	}
	if len(targets) == 0 {
		return
	}
	if err := srv.store.NotifyUsers(targets, caseID, kind, body); err != nil {
		srv.logError(nil, "notification_error", fmt.Sprintf("kind=%s case=%d: %v", kind, caseID, err))
	}
}

// orgWorkers resolves an organization's notification targets.
func (srv *Server) orgWorkers(orgID int64) []int64 {
	ids, err := srv.store.OrgWorkerIDs(orgID)
	if err != nil {
		srv.logError(nil, "notification_error", fmt.Sprintf("org workers %d: %v", orgID, err))
		return nil
	}
	return ids
}

// unitsWorkers resolves many units' workers in one query, for the
// events that address a whole case at once (issuance, a bulk
// completion): one NotifyUsers transaction for the event, not one
// fsynced transaction per unit.
func (srv *Server) unitsWorkers(orgIDs []int64) []int64 {
	ids, err := srv.store.OrgWorkerIDsFor(orgIDs)
	if err != nil {
		srv.logError(nil, "notification_error", fmt.Sprintf("units workers: %v", err))
		return nil
	}
	return ids
}

// notifyCaseSent fans out 照会の発出： one notification per
// recipient organization, addressed to that organization's workers.
func (srv *Server) notifyCaseSent(c model.Case, actorID int64) {
	recipients, err := srv.store.ListRecipients(c.ID)
	if err != nil {
		srv.logError(nil, "notification_error", fmt.Sprintf("case_sent recipients %d: %v", c.ID, err))
		return
	}
	body := fmt.Sprintf("照会「%s」が%sから発出されました", c.Title, c.SenderOrgName)
	orgIDs := make([]int64, len(recipients))
	for i, rec := range recipients {
		orgIDs[i] = rec.OrgID
	}
	srv.notifyUsers(srv.unitsWorkers(orgIDs), c.ID, model.NotifyCaseSent, body, actorID)
}

// notifyAnswerSubmitted fans out 回答の提出： the sender
// organization's workers + the case owner.
func (srv *Server) notifyAnswerSubmitted(c model.Case, rec model.Recipient, actorID int64) {
	ids := srv.orgWorkers(c.OwnerOrgID)
	if c.OwnerUserID > 0 {
		ids = append(ids, c.OwnerUserID)
	}
	body := fmt.Sprintf("%sが照会「%s」に回答を提出しました", rec.OrgName, c.Title)
	srv.notifyUsers(ids, c.ID, model.NotifyAnswerSubmitted, body, actorID)
}

// notifyRecipientAdded tells a unit added after issuance that the
// case is now theirs too. It is the 発出 notice they never got, so
// it goes to the whole unit's workers, like notifyCaseSent.
func (srv *Server) notifyRecipientAdded(c model.Case, rec model.Recipient, actorID int64) {
	body := fmt.Sprintf("照会「%s」の担当先に%sが追加されました", c.Title, rec.OrgName)
	srv.notifyUsers(srv.orgWorkers(rec.OrgID), c.ID, model.NotifyRecipientAdded, body, actorID)
}

// notifyRecipientException fans out 該当なし・対象外 to the side that
// did not decide it: a unit's 該当なし declaration goes to the
// consolidating unit, the consolidating unit's 対象外 to the unit
// taken out. The reason is in the notice — "you are out" without
// why sends people to the telephone.
func (srv *Server) notifyRecipientException(c model.Case, rec model.Recipient, status, reason string, actorID int64) {
	body := fmt.Sprintf("照会「%s」で%sは「%s」になりました（理由：%s）",
		c.Title, rec.OrgName, model.RecipientStatusLabel(status), reason)
	target := c.OwnerOrgID
	if status == model.RecipientExcluded {
		target = rec.OrgID
	}
	srv.notifyUsers(srv.orgWorkers(target), c.ID, model.NotifyRecipientExcepted, body, actorID)
}

// notifyProxySubmission tells an internal unit that the
// consolidating unit registered material in its name, with the
// received date and channel. Proxy entry that the named unit never
// hears about is exactly how a ledger starts lying quietly.
func (srv *Server) notifyProxySubmission(c model.Case, rec model.Recipient, version int, received, method string, actorID int64) {
	body := fmt.Sprintf("照会「%s」で%sの提出（第%d版）が代理記録されました（%sに%sで受領）",
		c.Title, rec.OrgName, version, received, model.ReceivedMethodLabel(method))
	srv.notifyUsers(srv.orgWorkers(rec.OrgID), c.ID, model.NotifyProxySubmission, body, actorID)
}

// notifyCaseCancelled tells every internal recipient unit and the
// watchers that the case is off, with the reason: people must stop
// working on it, and only a notice reaches the ones not looking.
func (srv *Server) notifyCaseCancelled(c model.Case, reason string, actorID int64) {
	var ids []int64
	recipients, err := srv.store.ListRecipients(c.ID)
	if err != nil {
		srv.logError(nil, "notification_error", fmt.Sprintf("case_cancelled recipients %d: %v", c.ID, err))
	}
	for _, rec := range recipients {
		ids = append(ids, srv.orgWorkers(rec.OrgID)...)
	}
	if watchers, err := srv.store.WatcherIDs(c.ID); err == nil {
		ids = append(ids, watchers...)
	}
	body := fmt.Sprintf("照会「%s」は中止・無効になりました（理由：%s）", c.Title, reason)
	srv.notifyUsers(ids, c.ID, model.NotifyCaseCancelled, body, actorID)
}

// notifyRecipientReviewed fans out the sender-side review outcomes
// that concern the recipient organization: 差し戻し
// (answer_returned) and 確認完了 (recipient_done), both addressed
// to that recipient organization's workers.
func (srv *Server) notifyRecipientReviewed(c model.Case, rec model.Recipient, status, reason string, actorID int64) {
	var kind, body string
	switch status {
	case model.RecipientReturned:
		kind = model.NotifyAnswerReturned
		body = fmt.Sprintf("照会「%s」への回答が差し戻されました（理由：%s）", c.Title, reason)
	case model.RecipientDone:
		kind = model.NotifyRecipientDone
		body = fmt.Sprintf("照会「%s」への回答の確認が完了しました", c.Title)
	default:
		return
	}
	srv.notifyUsers(srv.orgWorkers(rec.OrgID), c.ID, kind, body, actorID)
}

// notifyCaseComment fans out a case-level comment post (M-01):
// the case owner + the sender organization's workers + watchers.
func (srv *Server) notifyCaseComment(c model.Case, actor model.User) {
	ids := srv.orgWorkers(c.OwnerOrgID)
	if c.OwnerUserID > 0 {
		ids = append(ids, c.OwnerUserID)
	}
	watchers, err := srv.store.WatcherIDs(c.ID)
	if err != nil {
		srv.logError(nil, "notification_error", fmt.Sprintf("comment watchers %d: %v", c.ID, err))
	} else {
		ids = append(ids, watchers...)
	}
	body := fmt.Sprintf("%sさんが照会「%s」にコメントしました", actor.Name, c.Title)
	srv.notifyUsers(ids, c.ID, model.NotifyComment, body, actor.ID)
}

// notifyThreadComment fans out an assignment-thread post (M-02):
// the two organizations of the thread — the sender organization
// and that one recipient organization. Watchers are deliberately
// excluded (see the file header).
func (srv *Server) notifyThreadComment(c model.Case, rec model.Recipient, actor model.User) {
	ids := srv.orgWorkers(c.OwnerOrgID)
	ids = append(ids, srv.orgWorkers(rec.OrgID)...)
	body := fmt.Sprintf("%sさんが照会「%s」（%s宛て）の質疑スレッドに投稿しました",
		actor.Name, c.Title, rec.OrgName)
	srv.notifyUsers(ids, c.ID, model.NotifyThreadComment, body, actor.ID)
}

// --- Notifications page -------------------------------------------------

type notificationsData struct {
	Notifications []notificationItem
	Unread        int
}

// notificationItem is a notification with where opening it goes,
// decided from the case's state now, not when the event happened.
type notificationItem struct {
	model.Notification
	Destination string // "" when the notification has no visible case
	ActionLabel string
}

// notificationAsksForSubmission names the events whose whole
// point is that the reader's own unit has a submission to record:
// the case was issued to it, it was added after issuance, or its
// submission was sent back. Every other event — comments,
// questions, a submission by somebody else, completion, an
// exception, a cancellation, a deadline or extension notice, a
// common notice or a new template — is read on the case page,
// where the thing it announces actually is.
func notificationAsksForSubmission(kind string) bool {
	switch kind {
	case model.NotifyCaseSent, model.NotifyRecipientAdded, model.NotifyAnswerReturned:
		return true
	}
	return false
}

// decorateNotifications resolves each notification's destination
// in one bounded query for the page. A submission event opens the
// unit's own submission screen through /cases/{id}/submit (which
// resolves the row from the logged-in user and re-checks
// visibility) only while that row still waits — sent / drafting /
// returned on an open case. Opened late, after the submission was
// recorded, completed, excepted or the case closed, it goes to
// the case page instead of a form with nothing to do; so does a
// viewer, who cannot record anything. CaseID is already 0 for a
// case the user can no longer see (store/notifications.go), so
// nothing here can resurrect a hidden case.
func (srv *Server) decorateNotifications(user model.User, items []model.Notification) ([]notificationItem, error) {
	var caseIDs []int64
	if model.EffectiveRole(user.Role) != model.RoleViewer {
		for _, n := range items {
			if n.CaseID > 0 && notificationAsksForSubmission(n.Kind) {
				caseIDs = append(caseIDs, n.CaseID)
			}
		}
	}
	waiting, err := srv.store.ActionWaitingCaseIDs(user.OrgID, caseIDs)
	if err != nil {
		return nil, err
	}
	out := make([]notificationItem, 0, len(items))
	for _, n := range items {
		item := notificationItem{Notification: n, ActionLabel: "案件を開く"}
		if n.CaseID > 0 {
			item.Destination = fmt.Sprintf("/cases/%d", n.CaseID)
			if waiting[n.CaseID] && notificationAsksForSubmission(n.Kind) {
				item.Destination = fmt.Sprintf("/cases/%d/submit", n.CaseID)
				item.ActionLabel = "提出を記録"
			}
		}
		out = append(out, item)
	}
	return out, nil
}

// notificationsPage serves GET /notifications: the user's
// notifications, newest first. Merely viewing this page does not
// mark anything read — read state changes only through the
// explicit actions below (opening one, or "mark all read").
func (srv *Server) notificationsPage(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	items, err := srv.store.ListNotifications(user.ID, 100)
	if err != nil {
		fail(w, http.StatusInternalServerError, "通知の取得に失敗しました")
		return
	}
	unread, err := srv.store.CountUnreadNotifications(user.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "通知の取得に失敗しました")
		return
	}
	decorated, err := srv.decorateNotifications(user, items)
	if err != nil {
		fail(w, http.StatusInternalServerError, "通知の取得に失敗しました")
		return
	}
	srv.render(w, r, "notifications.html", "通知", notificationsData{
		Notifications: decorated, Unread: unread,
	})
}

// markAllNotificationsRead handles POST /notifications/read-all.
func (srv *Server) markAllNotificationsRead(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	if err := srv.store.MarkAllNotificationsRead(user.ID); err != nil {
		fail(w, http.StatusInternalServerError, "通知の更新に失敗しました")
		return
	}
	http.Redirect(w, r, "/notifications", http.StatusSeeOther)
}

// openNotification handles POST /notifications/{id}/open: marks
// the notification read and sends the user where the notification
// points now (decorateNotifications — the own submission screen
// for a submission event still waiting, the case otherwise).
// A notification that is not the user's is a 404, like everywhere
// else in the app.
func (srv *Server) openNotification(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な通知IDです")
		return
	}
	user := currentUser(r)
	n, err := srv.store.GetNotification(user.ID, id)
	if err != nil {
		fail(w, http.StatusNotFound, "通知が見つかりません")
		return
	}
	// The destination is resolved before the read mark, so a
	// failure here leaves the notification unread rather than
	// consumed by an error page.
	decorated, err := srv.decorateNotifications(user, []model.Notification{n})
	if err != nil {
		fail(w, http.StatusInternalServerError, "通知の取得に失敗しました")
		return
	}
	if err := srv.store.MarkNotificationRead(user.ID, id); err != nil {
		fail(w, http.StatusInternalServerError, "通知の更新に失敗しました")
		return
	}
	if decorated[0].Destination != "" {
		http.Redirect(w, r, decorated[0].Destination, http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/notifications", http.StatusSeeOther)
}
