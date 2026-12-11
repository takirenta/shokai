package web

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Accident exit screens (store/accident.go). The administrator is a
// system-wide account administrator, not a reader of every case, so
// nothing here lists or opens case content:
//
//   - Hiding works from a report: the people who CAN see the item
//     see its ID and case ID next to it, report that pair, and the
//     administrator types it in. The confirmation shows only
//     structural metadata (when, which version, how many rows hold
//     the same bytes) — never a title, filename or body.
//   - Orphaned cases are listed by UID, kind, status, deadline and
//     empty unit only.
//
// Physical deletion has no web route at all: it is the confirmed
// server command over store.PurgeHiddenItems.

// hiddenText is the tombstone shown wherever hidden content was.
func hiddenText(h model.AccidentHiding) string {
	if !h.IsHidden() {
		return ""
	}
	s := fmt.Sprintf("事故対応で非表示（理由分類：%s／管理者：%s／%s）",
		h.HiddenReasonLabel(), h.HiddenByName, h.HiddenAt.In(jst).Format("2006-01-02 15:04"))
	if !h.PurgedAt.IsZero() {
		s += "／物理削除済み"
	}
	return s
}

// commentText is a post's body, or its tombstone when hidden.
func commentText(c model.Comment) string {
	if c.IsHidden() {
		return hiddenText(c.AccidentHiding)
	}
	return c.Body
}

type adminAccidentsData struct {
	Item       *store.AccidentItem
	Categories []string
	Orphaned   []store.OrphanedCase
	Candidates []store.ReassignCandidate
	Notice     string
	Error      string
}

func (srv *Server) accidentsData() adminAccidentsData {
	d := adminAccidentsData{Categories: model.HideReasonCategories}
	d.Orphaned, _ = srv.store.ListOrphanedCases()
	d.Candidates, _ = srv.store.ListReassignCandidates()
	return d
}

func (srv *Server) renderAccidents(w http.ResponseWriter, r *http.Request, d adminAccidentsData) {
	srv.render(w, r, "admin_accidents.html", "事故対応", d)
}

// adminAccidents serves GET /admin/accidents.
func (srv *Server) adminAccidents(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	srv.renderAccidents(w, r, srv.accidentsData())
}

func accidentTriple(r *http.Request) (string, int64, int64, bool) {
	itemType := r.FormValue("item_type")
	id, err1 := strconv.ParseInt(r.FormValue("item_id"), 10, 64)
	caseID, err2 := strconv.ParseInt(r.FormValue("case_id"), 10, 64)
	ok := (itemType == store.AccidentSubmissionFile || itemType == store.AccidentFinalFile || itemType == store.AccidentSubmissionRef || itemType == store.AccidentFinalRef || itemType == store.AccidentComment) &&
		err1 == nil && err2 == nil && id > 0 && caseID > 0
	return itemType, id, caseID, ok
}

// adminAccidentLookup handles POST /admin/accidents/lookup: exact
// reported IDs in, minimal metadata out. A POST so the probe is
// CSRF-bound and the IDs stay out of URLs and history.
func (srv *Server) adminAccidentLookup(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	d := srv.accidentsData()
	itemType, id, caseID, ok := accidentTriple(r)
	if !ok {
		d.Error = "種別・項目ID・案件IDを、報告されたとおりに入力してください"
		srv.renderAccidents(w, r, d)
		return
	}
	it, err := srv.store.LookupAccidentItem(itemType, id, caseID)
	if err != nil {
		d.Error = "その組み合わせの項目はありません。IDと案件IDを確認してください"
		srv.renderAccidents(w, r, d)
		return
	}
	d.Item = &it
	srv.renderAccidents(w, r, d)
}

// adminAccidentHide handles POST /admin/accidents/hide. The reason
// is a required category; there is no free-text field to type the
// sensitive fact back into.
func (srv *Server) adminAccidentHide(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	if !confirmChecked(w, r, "元に戻せない非表示にする") {
		return
	}
	d := srv.accidentsData()
	itemType, id, caseID, ok := accidentTriple(r)
	if !ok {
		d.Error = "種別・項目ID・案件IDを、報告されたとおりに入力してください"
		srv.renderAccidents(w, r, d)
		return
	}
	n, err := srv.store.HideAccidentItem(currentUser(r).ID, itemType, id, caseID, r.FormValue("reason_category"))
	switch {
	case errors.Is(err, store.ErrInvalidHideCategory):
		d.Error = "理由分類を選んでください"
	case errors.Is(err, store.ErrAlreadyHidden):
		d.Error = "その項目は既に非表示です"
	case err != nil:
		d.Error = "その組み合わせの項目はありません。IDと案件IDを確認してください"
	case itemType != store.AccidentComment:
		d.Notice = fmt.Sprintf("提出ファイル・外部参照を非表示にしました（一致する %d 行）。画面・検索・ダウンロード・ZIP・CSV・JSONからは非表示の記録だけが見えます。物理削除はサーバコマンドで行ってください。外部システムや古いバックアップの複製は消えません。", n)
	default:
		d.Notice = "投稿を非表示にしました。画面・出力からは非表示の記録だけが見えます。物理削除はサーバコマンドで行ってください。"
	}
	if d.Error == "" {
		d.Orphaned, _ = srv.store.ListOrphanedCases()
	}
	srv.renderAccidents(w, r, d)
}

// adminReassignOrphaned handles
// POST /admin/accidents/orphaned/{id}/reassign. The store re-checks
// orphanhood and the target inside the transaction; a case whose
// unit has staff cannot move through here.
func (srv *Server) adminReassignOrphaned(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	caseID, err := pathID(r, "id")
	targetID, err2 := strconv.ParseInt(r.FormValue("target_user_id"), 10, 64)
	d := srv.accidentsData()
	if err != nil || err2 != nil || targetID <= 0 {
		d.Error = "移管先の担当者を選んでください"
		srv.renderAccidents(w, r, d)
		return
	}
	switch err := srv.store.ReassignOrphanedCase(currentUser(r).ID, caseID, targetID); {
	case err == nil:
		d = srv.accidentsData()
		d.Notice = "案件を移管しました。移管の記録は案件の履歴に残っています。"
	case errors.Is(err, store.ErrCaseNotOrphaned):
		d.Error = "その案件の取りまとめ部署には有効な担当者がいます。この画面では移管できません。"
	case errors.Is(err, store.ErrReassignTargetRecipient):
		d.Error = "移管先の部署はこの案件の担当先です。取りまとめと担当先は同じ部署にできないため、別の部署の担当者を選んでください。"
	case errors.Is(err, store.ErrInvalidReassignTarget):
		d.Error = "移管先は、有効な組織内部署の有効な担当者から選んでください"
	default:
		d.Error = "その案件はありません"
	}
	srv.renderAccidents(w, r, d)
}

// restoreAttachment handles
// POST /cases/{id}/attachments/{aid}/restore: the formal way back
// from a logical deletion, under the same authority that deleted
// it (the uploader, or an administrator of an involved unit), for
// working roles, audit-logged. This is ordinary attachment
// housekeeping, not an un-hide: accident-hidden items have no
// restore path.
func (srv *Server) restoreAttachment(w http.ResponseWriter, r *http.Request) {
	caseID, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	attID, err := pathID(r, "aid")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な添付IDです")
		return
	}
	user := currentUser(r)
	if !hasRole(user, model.RoleAdmin, model.RoleStaff) {
		fail(w, http.StatusForbidden, "この操作を行う権限がありません")
		return
	}
	c, err := srv.store.GetCaseInvolved(caseID, user.OrgID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	att, err := srv.store.GetAttachment(attID)
	if err != nil || att.CaseID != caseID || att.DeletedAt.IsZero() {
		fail(w, http.StatusNotFound, "添付ファイルが見つかりません")
		return
	}
	if att.UploadedBy != user.ID && !hasRole(user, model.RoleAdmin) {
		fail(w, http.StatusForbidden, "この添付ファイルを復元する権限がありません")
		return
	}
	if _, err := srv.store.RestoreAttachment(attID); err != nil {
		fail(w, http.StatusInternalServerError, "添付の復元に失敗しました")
		return
	}
	_ = srv.store.Audit(user.ID, "attachment.restore", "case", caseID,
		fmt.Sprintf("削除されていた添付ファイル「%s」を復元", att.FileName))
	// A current template coming back changes the set unfinished
	// units should use, exactly like an upload.
	if att.Kind == model.AttachmentTemplate && att.TemplateState == model.TemplateCurrent {
		srv.notifyTemplateUpdated(c, user.ID)
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
}
