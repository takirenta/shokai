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

// Next-edition preview (migration 0020 round). Creating the next
// edition used to be one button; over years that is how an
// abolished unit stays addressed, a transferred person stays
// named, and the current form stays in last year's case. Now the
// button opens a preview that names what changed and a person
// decides, and the POST re-plans in the transaction and refuses a
// stale preview. Authority is unchanged: the consolidating unit,
// the same rule as duplication.

type nextEditionData struct {
	Plan  store.NextEditionPlan
	Error string
	// Description is the 依頼文・説明 shown in the preview: the
	// previous edition's text on a fresh preview, and whatever
	// the person edited it to on an error re-render, so a refused
	// preview never throws the edit away.
	Description string
	// NoDeadlineConfirmed keeps the deadline-less confirmation
	// checked across an error re-render.
	NoDeadlineConfirmed bool
}

func (srv *Server) loadNextEdition(w http.ResponseWriter, r *http.Request) (model.Case, store.NextEditionPlan, bool) {
	var none model.Case
	var plan store.NextEditionPlan
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return none, plan, false
	}
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return none, plan, false
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseVisible(id, user.OrgID, user.ID)
	if err != nil || !caseOwnedByOrg(c, nil, user.OrgID) {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return none, plan, false
	}
	if c.Kind == model.CaseKindExternalOutgoing {
		fail(w, http.StatusBadRequest, "旧・外部への発照会（記録）の次回分は作成できません。"+legacyOutgoingRefused)
		return none, plan, false
	}
	plan, err = srv.store.PlanNextEdition(id, user.ID)
	if errors.Is(err, store.ErrNextEditionExists) {
		fail(w, http.StatusBadRequest, "既に次回分が登録されています")
		return none, plan, false
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "次回分の内容の取得に失敗しました")
		return none, plan, false
	}
	return c, plan, true
}

func (srv *Server) nextEditionForm(w http.ResponseWriter, r *http.Request) {
	_, plan, ok := srv.loadNextEdition(w, r)
	if !ok {
		return
	}
	srv.render(w, r, "next_edition.html", "定期照会の次回分",
		nextEditionData{Plan: plan, Description: plan.Source.Description})
}

func formIDs(r *http.Request, name string) ([]int64, bool) {
	var out []int64
	for _, v := range r.Form[name] {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			return nil, false
		}
		out = append(out, id)
	}
	return out, true
}

// nextEdition handles POST /cases/{id}/next-edition: only the
// confirmed preview creates anything.
func (srv *Server) nextEdition(w http.ResponseWriter, r *http.Request) {
	c, plan, ok := srv.loadNextEdition(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	description := plan.Source.Description
	if _, present := r.Form["description"]; present {
		description = r.FormValue("description")
	}
	renderErr := func(msg string) {
		srv.render(w, r, "next_edition.html", "定期照会の次回分", nextEditionData{Plan: plan, Error: msg,
			Description: description, NoDeadlineConfirmed: r.FormValue("no_deadline_confirm") == "1"})
	}
	if r.FormValue("confirm") == "" || r.FormValue("fingerprint") == "" {
		renderErr("内容を確認して、確認欄にチェックしてください。何も作成していません")
		return
	}
	// An external-origin edition is active the moment it is
	// created (there is no draft to fix it in), so a missing
	// external deadline needs the same explicit confirmation as
	// registering one by hand. An internal-origin edition is a
	// draft: the preview warns, and issuance asks then.
	if c.Kind == model.CaseKindExternalIncoming && plan.Deadline == "" &&
		r.FormValue("no_deadline_confirm") != "1" {
		renderErr("外部への提出期限が空欄です。期限なしで次回分を作成する場合は、その確認にチェックしてください。何も作成していません")
		return
	}
	owner, err := strconv.ParseInt(r.FormValue("owner_user_id"), 10, 64)
	if err != nil || owner < 0 {
		renderErr("案件担当者が不正です。何も作成していません")
		return
	}
	choices := store.NextEditionChoices{OwnerUserID: owner,
		RecipientActions: map[int64]string{}, ExpectedPrint: r.FormValue("fingerprint")}
	if _, present := r.Form["description"]; present {
		choices.Description = &description
	}
	for name, values := range r.Form {
		if !strings.HasPrefix(name, "recipient_") || len(values) != 1 {
			continue
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(name, "recipient_"), 10, 64)
		if err != nil || id <= 0 {
			renderErr("担当先の選択が不正です。何も作成していません")
			return
		}
		choices.RecipientActions[id] = values[0]
	}
	var valid bool
	if choices.AddOrgIDs, valid = formIDs(r, "add_org_id"); !valid {
		renderErr("追加する部署が不正です。何も作成していません")
		return
	}
	if choices.WatcherUserIDs, valid = formIDs(r, "watcher_user_id"); !valid {
		renderErr("関係者の選択が不正です。何も作成していません")
		return
	}
	if choices.TemplateIDs, valid = formIDs(r, "template_id"); !valid {
		renderErr("様式の選択が不正です。何も作成していません")
		return
	}
	user := currentUser(r)
	newID, err := srv.store.CreateNextEditionWithChoices(c.ID, user.ID, choices)
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNextEditionStale):
		renderErr("確認のあとで部署・担当者・様式の状況が変わりました。何も作成していません。新しい内容をもう一度確認してください")
		return
	case errors.Is(err, store.ErrNextEditionChoice):
		renderErr("選択を確認してください。すべての担当先に扱いを選び、同じ部署を2回残さず、担当先を1件以上残してください。何も作成していません")
		return
	case errors.Is(err, store.ErrNextEditionExists):
		fail(w, http.StatusBadRequest, "既に次回分が登録されています")
		return
	default:
		fail(w, http.StatusInternalServerError, "次回分の作成に失敗しました。何も作成していません（様式ファイルが読めない可能性があります）")
		return
	}
	_ = srv.store.Audit(user.ID, "case.duplicated", "case", c.ID,
		"定期照会の次回分が作成されました")
	_ = srv.store.Audit(user.ID, "case.duplicated", "case", newID,
		"定期照会の次回分として作成されました")
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", newID), http.StatusSeeOther)
}
