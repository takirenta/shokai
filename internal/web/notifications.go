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
		fmt.Printf("notification error (kind=%s case=%d): %v\n", kind, caseID, err)
	}
}

// orgWorkers resolves an organization's notification targets.
func (srv *Server) orgWorkers(orgID int64) []int64 {
	ids, err := srv.store.OrgWorkerIDs(orgID)
	if err != nil {
		fmt.Printf("notification error (org workers %d): %v\n", orgID, err)
		return nil
	}
	return ids
}

// notifyCaseSent fans out 照会の発出： one notification per
// recipient organization, addressed to that organization's workers.
func (srv *Server) notifyCaseSent(c model.Case, actorID int64) {
	recipients, err := srv.store.ListRecipients(c.ID)
	if err != nil {
		fmt.Printf("notification error (case_sent recipients %d): %v\n", c.ID, err)
		return
	}
	body := fmt.Sprintf("照会「%s」が%sから発出されました", c.Title, c.SenderOrgName)
	for _, rec := range recipients {
		srv.notifyUsers(srv.orgWorkers(rec.OrgID), c.ID, model.NotifyCaseSent, body, actorID)
	}
}

// notifyAnswerSubmitted fans out 回答の提出： the sender
// organization's workers + the case owner.
func (srv *Server) notifyAnswerSubmitted(c model.Case, rec model.Recipient, actorID int64) {
	ids := srv.orgWorkers(c.SenderOrgID)
	if c.OwnerUserID > 0 {
		ids = append(ids, c.OwnerUserID)
	}
	body := fmt.Sprintf("%sが照会「%s」に回答を提出しました", rec.OrgName, c.Title)
	srv.notifyUsers(ids, c.ID, model.NotifyAnswerSubmitted, body, actorID)
}

// notifyRecipientReviewed fans out the sender-side review outcomes
// that concern the recipient organization: 差し戻し
// (answer_returned) and 確認完了 (recipient_done), both addressed
// to that recipient organization's workers.
func (srv *Server) notifyRecipientReviewed(c model.Case, rec model.Recipient, status string, actorID int64) {
	var kind, body string
	switch status {
	case model.RecipientReturned:
		kind = model.NotifyAnswerReturned
		body = fmt.Sprintf("照会「%s」への回答が%sから差し戻されました", c.Title, c.SenderOrgName)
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
	ids := srv.orgWorkers(c.SenderOrgID)
	if c.OwnerUserID > 0 {
		ids = append(ids, c.OwnerUserID)
	}
	watchers, err := srv.store.WatcherIDs(c.ID)
	if err != nil {
		fmt.Printf("notification error (comment watchers %d): %v\n", c.ID, err)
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
	ids := srv.orgWorkers(c.SenderOrgID)
	ids = append(ids, srv.orgWorkers(rec.OrgID)...)
	body := fmt.Sprintf("%sさんが照会「%s」（%s宛て）の質疑スレッドに投稿しました",
		actor.Name, c.Title, rec.OrgName)
	srv.notifyUsers(ids, c.ID, model.NotifyThreadComment, body, actor.ID)
}

// --- Notifications page -------------------------------------------------

type notificationsData struct {
	Notifications []model.Notification
	Unread        int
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
	srv.render(w, r, "notifications.html", "通知", notificationsData{
		Notifications: items, Unread: unread,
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
// the notification read and sends the user to its case
// (click-through). A notification that is not the user's is a 404,
// like everywhere else in the app.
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
	if err := srv.store.MarkNotificationRead(user.ID, id); err != nil {
		fail(w, http.StatusInternalServerError, "通知の更新に失敗しました")
		return
	}
	if n.CaseID > 0 {
		http.Redirect(w, r, fmt.Sprintf("/cases/%d", n.CaseID), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/notifications", http.StatusSeeOther)
}
