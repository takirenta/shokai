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

// Exceptions without lying (migration 0016): 該当なし・対象外 rows,
// reasoned 差し戻し / completion / reopening, and recipients added
// after issuance. Case-level 中止・無効 and reasoned closure live in
// updateCaseStatus (handlers.go); proxy registration in
// submissions.go.
//
// The authority rules are the point, so they are stated once here:
//
//   - 該当なし is the submitting side's own declaration. An internal
//     unit declares it for its own row only; the consolidating unit
//     may not declare another unit has nothing to report. The one
//     exception is an external organization, which never logs in —
//     the consolidating unit records its 該当なし, reason and all,
//     exactly as it proxy-registers its files.
//   - 対象外 is the consolidating unit's decision, and the only exit
//     for a recipient with history. Rows are never removed.
//   - 確認中・差し戻し・完了・送付済に戻す stay the consolidating unit's
//     review flow.
//   - Nothing here moves on a draft (the edit screen owns that
//     state) or on a terminal case （締切・完了 / 提出済 / 中止・無効）.
//
// Reasons are required wherever the ledger would otherwise assert
// something nobody can check later: both exceptions, a return,
// completion with nothing submitted, and reopening a settled row.
// A reason is case-visible (it sits in the activity stream like a
// deadline-change reason), so it explains the status; submitted
// contents stay behind the submission visibility rule as before.

// recipientTransitionProblem says why a row may not move from its
// current status to next, or "" when it may. hasResponse is whether
// anything was actually submitted (store.RecipientHasResponse).
func recipientTransitionProblem(rec model.Recipient, next, reason string, hasResponse bool) string {
	from := rec.Status
	needReason := func(what string) string {
		if reason == "" {
			return what + "には理由が必要です（理由は履歴に残ります）"
		}
		return ""
	}
	switch next {
	case model.RecipientNotApplicable:
		// Before anything is submitted, or after a return when the
		// unit finds it has nothing after all. A submitted row is
		// corrected by a new version or taken out by the
		// consolidating unit, not retroactively declared empty.
		if from != model.RecipientSent && from != model.RecipientDrafting && from != model.RecipientReturned {
			return "該当なしにできるのは、送付済・作成中・差し戻しの担当先だけです"
		}
		return needReason("該当なし")
	case model.RecipientExcluded:
		if from == model.RecipientNotSent || model.RecipientIsResolved(from) {
			return "対象外にできるのは、まだ決着していない担当先だけです（決着済みは先に送付済へ戻してください）"
		}
		return needReason("対象外")
	case model.RecipientReviewing:
		if from != model.RecipientAnswered {
			return "確認中にできるのは、提出済みの担当先だけです"
		}
	case model.RecipientReturned:
		if from != model.RecipientAnswered && from != model.RecipientReviewing {
			return "差し戻せるのは、提出済み・確認中の担当先だけです"
		}
		return needReason("差し戻し")
	case model.RecipientDone:
		if from == model.RecipientNotSent || model.RecipientIsResolved(from) {
			return "この担当先は現在のステータスでは完了にできません"
		}
		if !hasResponse {
			return needReason("提出物・回答がない担当先の完了")
		}
	case model.RecipientSent:
		if from == model.RecipientNotSent || from == model.RecipientSent {
			return "この担当先は既に送付済か、まだ送付されていません"
		}
		// Reopening anything settled or submitted rewrites what the
		// ledger said; it needs a stated reason. 作成中・差し戻し back
		// to 送付済 asserts nothing new.
		if model.RecipientIsResolved(from) || from == model.RecipientAnswered || from == model.RecipientReviewing {
			return needReason("決着済み・提出済みの担当先を送付済へ戻すこと")
		}
	default:
		return "不正なステータスです"
	}
	return ""
}

// updateRecipientStatus handles POST
// /cases/{id}/recipients/{rid}/status: the review flow and the two
// exceptions, under the authority rules at the top of this file.
func (srv *Server) updateRecipientStatus(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	caseID, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	rid, err := pathID(r, "rid")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な宛先IDです")
		return
	}
	status := r.FormValue("status")
	switch status {
	case model.RecipientReviewing, model.RecipientReturned, model.RecipientDone,
		model.RecipientSent, model.RecipientNotApplicable, model.RecipientExcluded:
	default:
		fail(w, http.StatusBadRequest, "不正なステータスです")
		return
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseVisible(caseID, user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	rec, err := srv.store.GetRecipient(rid)
	if err != nil || rec.CaseID != caseID {
		fail(w, http.StatusNotFound, "宛先が見つかりません")
		return
	}
	owner := caseOwnedByOrg(c, nil, user.OrgID)
	if status == model.RecipientNotApplicable {
		ownRow := rec.OrgID == user.OrgID
		externalRecord := owner && rec.OrgKind == model.OrgKindExternal
		if !ownRow && !externalRecord {
			fail(w, http.StatusNotFound, "宛先が見つかりません")
			return
		}
	} else if !owner {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	if !c.IsOpenForWork() {
		fail(w, http.StatusBadRequest, "下書き・締切済み・提出済み・中止・無効の案件では担当先のステータスを変更できません")
		return
	}
	reason := strings.TrimSpace(r.FormValue("reason"))
	states, err := srv.store.CaseRecipientStates(caseID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "提出状況の取得に失敗しました")
		return
	}
	shown, err := store.ParseRecipientState(r.FormValue("expected_state"))
	if err != nil || shown != states[rid] {
		fail(w, http.StatusConflict, "この画面を開いたあとに、提出・回答・ステータスのどれかが変わっています。何も変更していません。画面を再読み込みして、最新の版を確認してから操作してください")
		return
	}
	hasResponse := states[rid].HasResponse
	if problem := recipientTransitionProblem(rec, status, reason, hasResponse); problem != "" {
		fail(w, http.StatusBadRequest, problem)
		return
	}
	detail := fmt.Sprintf("%s のステータスを「%s」から「%s」に変更",
		rec.OrgName, model.RecipientStatusLabel(rec.Status), model.RecipientStatusLabel(status))
	if status == model.RecipientDone && !hasResponse {
		detail += "（提出物・回答なし）"
	}
	if reason != "" {
		detail += "（理由：" + reason + "）"
	}
	if err := srv.store.SetRecipientStatusWithReasonAudited(rid, shown, status, reason, user.ID,
		store.AuditRecord{ActorID: user.ID, Action: "recipient.status", EntityType: "case", EntityID: caseID, Detail: detail}); err != nil {
		if errors.Is(err, store.ErrStaleState) || errors.Is(err, store.ErrRecipientNotEditable) || errors.Is(err, store.ErrCaseArchived) {
			fail(w, http.StatusConflict, "提出・回答・ステータスが変わっています。何も変更していません。画面を再読み込みしてください")
			return
		}
		fail(w, http.StatusInternalServerError, "ステータスの更新に失敗しました")
		return
	}
	switch {
	case model.RecipientIsException(status):
		srv.notifyRecipientException(c, rec, status, reason, user.ID)
	case status == model.RecipientReturned:
		// The reason belongs in the conversation, not only in the
		// log: the Q&A thread is where the unit will answer it.
		// External outgoing has no threads (the counterparty never
		// logs in); there the history is the record.
		if c.Kind != model.CaseKindExternalOutgoing {
			_, _ = srv.store.AddAssignmentComment(caseID, rid, user.ID, "差し戻し理由："+reason)
		}
		srv.notifyRecipientReviewed(c, rec, status, reason, user.ID)
	default:
		srv.notifyRecipientReviewed(c, rec, status, reason, user.ID)
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
}

// recipientCandidates lists the organizations that may still be
// added to an issued case: active, of the kind the case addresses,
// not already on it, and not the sender (an incoming case's
// consolidating unit may be added — it usually has its own share).
// The same shape ValidateCaseParties enforces, so the screen never
// offers what the handler would refuse.
func (srv *Server) recipientCandidates(c model.Case, recipients []model.Recipient) []model.Organization {
	if !c.IsOpenForWork() {
		return nil
	}
	orgs, err := srv.store.ListOrganizations()
	if err != nil {
		return nil
	}
	have := map[int64]bool{}
	for _, rec := range recipients {
		have[rec.OrgID] = true
	}
	want := model.OrgKindInternal
	if c.Kind == model.CaseKindExternalOutgoing {
		want = model.OrgKindExternal
	}
	var out []model.Organization
	for _, o := range orgs {
		if o.Kind == want && o.Active && !have[o.ID] &&
			(c.Kind == model.CaseKindExternalIncoming || o.ID != c.SenderOrgID) {
			out = append(out, o)
		}
	}
	return out
}

// addRecipients handles POST /cases/{id}/recipients: recipients
// added after issuance. The case definition stays locked —
// questions do not change — but a unit forgotten at issuance, or
// created by a reorganization mid-round, must be addable or the
// round finishes in mail. New rows start 送付済（未回答）, are
// notified, and leave only through 対象外.
func (srv *Server) addRecipients(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseInvolved(id, user.OrgID)
	if err != nil || !caseOwnedByOrg(c, nil, user.OrgID) {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	if !c.IsOpenForWork() {
		fail(w, http.StatusBadRequest, "担当先を追加できるのは、発出後でまだ終わっていない案件だけです（下書きは編集画面で変更してください）")
		return
	}
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	var orgIDs []int64
	for _, v := range r.Form["recipient_org_id"] {
		if orgID, err := strconv.ParseInt(v, 10, 64); err == nil && orgID > 0 {
			orgIDs = append(orgIDs, orgID)
		}
	}
	if len(orgIDs) == 0 {
		fail(w, http.StatusBadRequest, "追加する担当先を選んでください")
		return
	}
	// Only the sender and consolidating unit count as "existing"
	// here, so a new row must be an active party of the right kind
	// even when the case's own units have since been deactivated.
	existing := map[int64]bool{c.SenderOrgID: true, c.OwnerOrgID: true}
	if err := srv.store.ValidateCaseParties(c.Kind, c.SenderOrgID, c.OwnerOrgID, orgIDs, existing); err != nil {
		fail(w, http.StatusBadRequest, "案件種類に対して担当先の組み合わせが正しくありません（廃止された部署・組織は追加できません）")
		return
	}
	added, err := srv.store.AddRecipients(id, orgIDs)
	if errors.Is(err, store.ErrRecipientExists) {
		fail(w, http.StatusBadRequest, "既に担当先になっている部署・組織が含まれています")
		return
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "担当先の追加に失敗しました")
		return
	}
	for _, rec := range added {
		_ = srv.store.Audit(user.ID, "recipient.add", "case", id,
			fmt.Sprintf("発出後に担当先を追加：%s（送付済（未回答）から）", rec.OrgName))
		if rec.OrgKind == model.OrgKindInternal {
			srv.notifyRecipientAdded(c, rec, user.ID)
		}
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", id), http.StatusSeeOther)
}
