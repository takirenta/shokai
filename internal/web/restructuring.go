package web

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Restructuring screens (migration 0020). Deactivating an internal
// unit goes through here and only here: the edit form and the unit
// CSV refuse it, because a successor, the open work, the watchers
// and the children are decisions, not a checkbox. The preview shows
// counts and, for blocked rows, UID and reason only — administrators
// manage accounts system-wide but read cases inside their own
// visibility (the orphaned-case convention).

type restructureData struct {
	Preview    store.RestructuringPreview
	Candidates []model.Organization
	ShowApply  bool
	Error      string
}

func parseRestructuringOptions(v url.Values) store.RestructuringOptions {
	successor, _ := strconv.ParseInt(v.Get("successor_id"), 10, 64)
	return store.RestructuringOptions{
		SuccessorID:         successor,
		TransferUsers:       v.Get("transfer_users") != "",
		TransferOwned:       v.Get("transfer_owned") != "",
		TransferRecipients:  v.Get("transfer_recipients") != "",
		WatcherAction:       v.Get("watcher_action"),
		ChildMode:           v.Get("child_mode"),
		LeaveBlocked:        v.Get("leave_blocked") != "",
		ExpectedFingerprint: v.Get("fingerprint"),
	}
}

func (srv *Server) renderRestructure(w http.ResponseWriter, r *http.Request, org model.Organization, opts store.RestructuringOptions, showApply bool, msg string) {
	preview, err := srv.store.PreviewRestructuring(org.ID, opts)
	if err != nil {
		if errors.Is(err, store.ErrInvalidSuccessor) {
			fail(w, http.StatusBadRequest, "後継部署は、有効な自組織の部署で、この部署自身やその配下でないものだけ選べます")
			return
		}
		fail(w, http.StatusInternalServerError, "組織改編の内容の取得に失敗しました")
		return
	}
	candidates, err := srv.store.SuccessorCandidates(org.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "後継部署候補の取得に失敗しました")
		return
	}
	srv.render(w, r, "admin_restructure.html", "組織改編・廃止", restructureData{
		Preview: preview, Candidates: candidates, ShowApply: showApply, Error: msg})
}

// adminRestructureForm serves GET /admin/orgs/{id}/restructure.
// Choices travel in the query so the preview below the form is
// always the preview of exactly what is selected; nothing is
// written until the confirmation form is posted.
func (srv *Server) adminRestructureForm(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	org, ok := srv.adminTargetOrg(w, r)
	if !ok {
		return
	}
	if org.Kind != model.OrgKindInternal {
		fail(w, http.StatusBadRequest, "組織改編は自組織の部署だけです（外部組織は記録のみで、仕事を持ちません）")
		return
	}
	q := r.URL.Query()
	opts := parseRestructuringOptions(q)
	if !q.Has("successor_id") {
		opts.SuccessorID = org.SuccessorOrgID
	}
	srv.renderRestructure(w, r, org, opts, q.Get("preview") != "", "")
}

func (srv *Server) adminRestructureApply(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	org, ok := srv.adminTargetOrg(w, r)
	if !ok {
		return
	}
	if org.Kind != model.OrgKindInternal {
		fail(w, http.StatusBadRequest, "組織改編は自組織の部署だけです")
		return
	}
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	opts := parseRestructuringOptions(r.Form)
	if r.FormValue("confirm") == "" || opts.ExpectedFingerprint == "" {
		srv.renderRestructure(w, r, org, opts, true, "内容を確認して、確認欄にチェックしてください。何も変更していません")
		return
	}
	_, err := srv.store.ApplyRestructuring(currentUser(r).ID, org.ID, opts)
	switch {
	case err == nil:
		http.Redirect(w, r, "/admin/orgs", http.StatusSeeOther)
	case errors.Is(err, store.ErrRestructuringStale):
		opts.ExpectedFingerprint = ""
		srv.renderRestructure(w, r, org, opts, true, "確認のあとで案件・利用者・部署の状況が変わりました。何も変更していません。新しい内容をもう一度確認してください")
	case errors.Is(err, store.ErrRestructuringChoice):
		opts.ExpectedFingerprint = ""
		srv.renderRestructure(w, r, org, opts, true, "選択が足りません。後継部署なしでは移管できません。利用者を移すときは関係者の扱いを、移管できないものがあるときは旧部署に残すかどうかを選んでください。何も変更していません")
	case errors.Is(err, store.ErrInvalidSuccessor):
		fail(w, http.StatusBadRequest, "後継部署は、有効な自組織の部署で、この部署自身やその配下でないものだけ選べます")
	default:
		fail(w, http.StatusInternalServerError, "組織改編に失敗しました。何も変更していません")
	}
}
