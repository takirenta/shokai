package web

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Bulk recipient work, common notices and template notification
// (migration 0019 round).
//
// Bulk is exactly three mechanical actions the consolidating unit
// does by the dozen — start reviewing, complete, record a reminder
// — and nothing else. 差し戻し・該当なし・対象外・送付済に戻す stay
// one row at a time: each is a judgement about one unit with its
// own reason. Eligibility is the single-row table
// (recipientTransitionProblem / remindableStatus), checked for
// every selected row before anything is written, so an exception
// row, a terminal row or a no-submission completion without a
// reason refuses the whole action instead of silently succeeding
// for the rest. The store then re-reads every row inside one
// transaction (see store/bulk.go). Every bulk form carries an
// explicit confirmation checkbox the server requires: a stray
// submit is not a decision about thirty units.

type bulkRecipientView struct {
	model.Recipient
	HasResponse bool
	StateToken  string // status and latest versions shown
}

// bulkViews splits a case's recipients into the three bulk lists
// the detail page offers a manager of an open case. A row appears
// only where the single-row rules would let it move (completion
// with nothing submitted appears, marked, because it is allowed
// with a reason — hiding it would send that work back to mail).
func (srv *Server) bulkViews(recipients []model.Recipient, states map[int64]store.RecipientState) (review, complete, remind []bulkRecipientView) {
	for _, rec := range recipients {
		v := bulkRecipientView{Recipient: rec, HasResponse: states[rec.ID].HasResponse, StateToken: states[rec.ID].Token()}
		if rec.Status == model.RecipientAnswered {
			review = append(review, v)
		}
		if rec.Status != model.RecipientNotSent && !model.RecipientIsResolved(rec.Status) {
			complete = append(complete, v)
		}
		if remindableStatus(rec.Status) {
			remind = append(remind, v)
		}
	}
	return review, complete, remind
}

// managedOpenCase resolves the case for a bulk/notice POST: staff
// or admin of the consolidating unit, case open for work. Anything
// else is the usual 404 (or 400 for a case that is simply over).
func (srv *Server) managedOpenCase(w http.ResponseWriter, r *http.Request) (model.Case, model.User, bool) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return model.Case{}, model.User{}, false
	}
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return model.Case{}, model.User{}, false
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseInvolved(id, user.OrgID)
	if err != nil || !caseOwnedByOrg(c, nil, user.OrgID) {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return model.Case{}, model.User{}, false
	}
	if !c.IsOpenForWork() {
		fail(w, http.StatusBadRequest, "下書き・締切済み・提出済み・中止・無効の案件ではこの操作はできません")
		return model.Case{}, model.User{}, false
	}
	return c, user, true
}

// selectedRecipientIDs parses the checkbox column strictly: an
// unparseable or duplicated ID is a broken form, not something to
// quietly drop from a bulk action.
func selectedRecipientIDs(r *http.Request) ([]int64, bool) {
	if err := r.ParseForm(); err != nil {
		return nil, false
	}
	seen := map[int64]bool{}
	var out []int64
	for _, v := range r.Form["recipient_id"] {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 || seen[id] {
			return nil, false
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, len(out) > 0
}

func bulkConflict(w http.ResponseWriter) {
	fail(w, http.StatusBadRequest, "選んだ担当先の状況が変わっているか、対象にできない担当先が含まれています。何も変更していません。画面を再読み込みして確認してください")
}

// bulkRecipientStatus handles POST /cases/{id}/recipients/bulk-status
// with status reviewing or done only.
func (srv *Server) bulkRecipientStatus(w http.ResponseWriter, r *http.Request) {
	c, user, ok := srv.managedOpenCase(w, r)
	if !ok {
		return
	}
	status := r.FormValue("status")
	if status != model.RecipientReviewing && status != model.RecipientDone {
		fail(w, http.StatusBadRequest, "一括でできるのは確認中と完了だけです（差し戻し・該当なし・対象外・再開は担当先ごとに理由を書いてください）")
		return
	}
	if r.FormValue("confirm") != "1" {
		fail(w, http.StatusBadRequest, "選んだ担当先すべてに適用することの確認にチェックしてください")
		return
	}
	ids, ok := selectedRecipientIDs(r)
	if !ok {
		fail(w, http.StatusBadRequest, "担当先を選んでください")
		return
	}
	// The one reason a bulk completion can need. It is stored only
	// on the rows with nothing submitted; rows that did submit are
	// completed on their submission, not on somebody else's reason.
	reason := strings.TrimSpace(r.FormValue("reason"))
	// The whole case in two queries, not two per selected row: a
	// 180-unit completion is the ordinary end of a deadline day.
	recipients, err := srv.store.ListRecipients(c.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "提出状況の取得に失敗しました")
		return
	}
	byID := map[int64]model.Recipient{}
	for _, rec := range recipients {
		byID[rec.ID] = rec
	}
	states, err := srv.store.CaseRecipientStates(c.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "提出状況の取得に失敗しました")
		return
	}
	var rows []store.BulkTransition
	for _, id := range ids {
		rec, ok := byID[id]
		if !ok {
			bulkConflict(w)
			return
		}
		// The state the screen showed, not the one just re-read:
		// eligibility is judged on current rows, but the store
		// refuses the whole action when a version landed since.
		shown, err := store.ParseRecipientState(r.FormValue(fmt.Sprintf("expected_%d", id)))
		if err != nil || shown != states[id] {
			bulkConflict(w)
			return
		}
		has := states[id].HasResponse
		if problem := recipientTransitionProblem(rec, status, reason, has); problem != "" {
			fail(w, http.StatusBadRequest, fmt.Sprintf("%s（%s）：%s。何も変更していません",
				rec.OrgName, model.RecipientStatusLabel(rec.Status), problem))
			return
		}
		rowReason := ""
		detail := fmt.Sprintf("%s のステータスを「%s」から「%s」に変更（一括）",
			rec.OrgName, model.RecipientStatusLabel(rec.Status), model.RecipientStatusLabel(status))
		if status == model.RecipientDone && !has {
			rowReason = reason
			detail += "（提出物・回答なし）（理由：" + reason + "）"
		}
		rows = append(rows, store.BulkTransition{Recipient: rec, State: shown, Reason: rowReason, AuditDetail: detail})
	}
	if err := srv.store.ApplyBulkRecipientStatus(c.ID, status, user.ID, rows); err != nil {
		if errors.Is(err, store.ErrBulkConflict) || errors.Is(err, store.ErrNoBulkTargets) {
			bulkConflict(w)
			return
		}
		fail(w, http.StatusInternalServerError, "一括変更に失敗しました。何も変更していません")
		return
	}
	if status == model.RecipientDone {
		// The same notice notifyRecipientReviewed sends one row,
		// once for every unit completed: a transaction per unit
		// made the manager wait out 180 fsyncs (load test).
		orgIDs := make([]int64, len(rows))
		for i, row := range rows {
			orgIDs[i] = row.Recipient.OrgID
		}
		srv.notifyUsers(srv.unitsWorkers(orgIDs), c.ID, model.NotifyRecipientDone,
			fmt.Sprintf("照会「%s」への回答の確認が完了しました", c.Title), user.ID)
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", c.ID), http.StatusSeeOther)
}

// bulkRemind handles POST /cases/{id}/recipients/bulk-remind: the
// selected rows, or with scope=all_missing every recipient still
// missing at POST time — the record offered after copying the
// reminder text. Shokai sends nothing either way; the confirmation
// says the contact actually happened outside it.
func (srv *Server) bulkRemind(w http.ResponseWriter, r *http.Request) {
	c, user, ok := srv.managedOpenCase(w, r)
	if !ok {
		return
	}
	if r.FormValue("confirm") != "1" {
		fail(w, http.StatusBadRequest, "実際に連絡したことの確認にチェックしてください（Shokaiは送信しません）")
		return
	}
	method := r.FormValue("method")
	switch method {
	case model.ReminderPhone, model.ReminderMail, model.ReminderOther:
	default:
		fail(w, http.StatusBadRequest, "実際に連絡した手段（メール・電話・チャットなど）を選んでください。Shokaiは送信も通知もせず、記録だけを残します")
		return
	}
	var ids []int64 // nil = recompute all missing in the transaction
	if r.FormValue("scope") != "all_missing" {
		var ok bool
		ids, ok = selectedRecipientIDs(r)
		if !ok {
			fail(w, http.StatusBadRequest, "担当先を選んでください")
			return
		}
	}
	_, err := srv.store.RecordReminders(c.ID, ids, user.ID, method, strings.TrimSpace(r.FormValue("note")))
	switch {
	case errors.Is(err, store.ErrNoBulkTargets):
		fail(w, http.StatusBadRequest, "いま催促できる担当先はありません（そろったか、状況が変わっています）。何も記録していません")
		return
	case errors.Is(err, store.ErrBulkConflict):
		bulkConflict(w)
		return
	case err != nil:
		fail(w, http.StatusInternalServerError, "催促の記録に失敗しました。何も記録していません")
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", c.ID), http.StatusSeeOther)
}

// notifyUnfinishedAndWatchers is the fixed audience of a common
// notice and a template change: unfinished internal recipient
// units (assignee when valid, else the unit's workers — see
// store.UnfinishedRecipientNotificationIDs) plus the case's
// watchers, who asked to follow it. Done / 該当なし / 対象外 units
// and external organizations are never in it.
func (srv *Server) notifyUnfinishedAndWatchers(c model.Case, kind, body string, actorID int64) {
	ids, err := srv.store.UnfinishedRecipientNotificationIDs(c.ID)
	if err != nil {
		srv.logError(nil, "notification_error", fmt.Sprintf("%s recipients %d: %v", kind, c.ID, err))
	}
	if watchers, err := srv.store.WatcherIDs(c.ID); err == nil {
		ids = append(ids, watchers...)
	}
	srv.notifyUsers(ids, c.ID, kind, body, actorID)
}

// addNotice handles POST /cases/{id}/notices: the consolidating
// unit's common notice. It is a case-level comment (visible to
// everyone who can see the case, watchers included; append-only;
// accident-hideable), labelled as a notice and notified to
// unfinished units and watchers. The notification does not copy
// the body, so hiding the notice later hides all of it. Private
// Q&A is untouched: a notice has no recipient.
func (srv *Server) addNotice(w http.ResponseWriter, r *http.Request) {
	c, user, ok := srv.managedOpenCase(w, r)
	if !ok {
		return
	}
	body := strings.TrimSpace(r.FormValue("body"))
	if body == "" {
		fail(w, http.StatusBadRequest, "共通連絡の本文を入力してください")
		return
	}
	if _, err := srv.store.AddNotice(c.ID, user.ID, body); err != nil {
		fail(w, http.StatusInternalServerError, "共通連絡の保存に失敗しました")
		return
	}
	srv.notifyUnfinishedAndWatchers(c, model.NotifyCommonNotice,
		fmt.Sprintf("照会「%s」に取りまとめ部署から共通連絡があります", c.Title), user.ID)
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", c.ID), http.StatusSeeOther)
}

// notifyTemplateUpdated tells unfinished units and watchers that
// the current template set changed, on an open case only — a draft
// has been sent to nobody and a finished round owes nothing. No
// filename in the notice: the case page shows current and old, and
// a later-deleted file's name should not live on in inboxes.
func (srv *Server) notifyTemplateUpdated(c model.Case, actorID int64) {
	if !c.IsOpenForWork() {
		return
	}
	srv.notifyUnfinishedAndWatchers(c, model.NotifyTemplateUpdated,
		fmt.Sprintf("照会「%s」の現行様式が追加・差し替えされました。案件ページの現行様式を使ってください", c.Title), actorID)
}
