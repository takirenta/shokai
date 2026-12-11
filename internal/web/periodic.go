package web

import (
	"errors"
	"fmt"
	"net/http"
	"shokai/internal/model"
	"shokai/internal/store"
	"strconv"
)

func (srv *Server) loadPeriodicManaged(w http.ResponseWriter, r *http.Request) (model.Case, bool) {
	var none model.Case
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return none, false
	}
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, 400, "不正な案件IDです")
		return none, false
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseInvolved(id, user.OrgID)
	if err != nil {
		fail(w, 404, "案件が見つかりません")
		return none, false
	}
	recs, _ := srv.store.ListRecipients(id)
	if !caseOwnedByOrg(c, recs, user.OrgID) {
		fail(w, 404, "案件が見つかりません")
		return none, false
	}
	return c, true
}
func (srv *Server) linkPrevious(w http.ResponseWriter, r *http.Request) {
	c, ok := srv.loadPeriodicManaged(w, r)
	if !ok {
		return
	}
	_ = r.ParseForm()
	prev, _ := strconv.ParseInt(r.FormValue("previous_case_id"), 10, 64)
	if err := srv.store.LinkPreviousEdition(c.ID, prev, currentUser(r).OrgID); err != nil {
		fail(w, 400, "前回分として結び付けられません。区分・発出元が同じで定期区分の合う、自組織が関係する案件だけを選べます")
		return
	}
	_ = srv.store.Audit(currentUser(r).ID, "case.periodic_link", "case", c.ID, "前回分と結び付けられました")
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", c.ID), 303)
}
func (srv *Server) setPeriodic(w http.ResponseWriter, r *http.Request) {
	c, ok := srv.loadPeriodicManaged(w, r)
	if !ok {
		return
	}
	_ = r.ParseForm()
	v := r.FormValue("cadence")
	if err := srv.store.SetCadence(c.ID, v); err != nil {
		fail(w, 400, "定期区分を保存できません。過去の回と結び付いた案件は単発に戻せません")
		return
	}
	label := model.CadenceLabel(v)
	if label == "" {
		label = "単発"
	}
	_ = srv.store.Audit(currentUser(r).ID, "case.periodic", "case", c.ID, "定期区分を「"+label+"」にした")
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", c.ID), 303)
}
func (srv *Server) copyPreviousAnswer(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	data, ok := srv.loadAnswerContext(w, r)
	if !ok {
		return
	}
	if !data.Editable {
		fail(w, 403, "この宛先の回答は現在のステータスでは編集できません")
		return
	}
	_ = r.ParseForm()
	if len(data.PreviousAnswers) == 0 {
		fail(w, 400, "コピーできる前回回答がありません")
		return
	}
	if len(data.Drafts) > 0 && r.FormValue("overwrite") == "" {
		fail(w, 400, "既存の下書きがあります。上書きする場合だけ確認欄にチェックしてください")
		return
	}
	token := r.FormValue("answer_token")
	if token == "" {
		fail(w, 409, "回答の状況が変わっています。画面を再読み込みしてください。何も保存していません")
		return
	}
	audit := store.AuditRecord{ActorID: currentUser(r).ID, Action: "recipient.answer_draft",
		EntityType: "case", EntityID: data.Case.ID, Detail: "前回回答を下書きにコピー"}
	if err := srv.store.SaveDraftAnswersGuarded(data.Recipient.ID, data.PreviousAnswers, token, data.Proxy, &audit); err != nil {
		if errors.Is(err, store.ErrStaleState) || errors.Is(err, store.ErrRecipientNotEditable) {
			fail(w, 409, "この画面を開いたあとに下書き・提出・ステータスが変わっています。何も保存していません。画面を再読み込みしてください")
			return
		}
		fail(w, 500, "下書きの保存に失敗しました")
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d/recipients/%d/answer", data.Case.ID, data.Recipient.ID), 303)
}
