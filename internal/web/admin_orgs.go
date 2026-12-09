package web

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"shokai/internal/model"
	"shokai/internal/store"
)

// --- Admin: organization management (requirements U-04) -------------
//
// Admin-only screens for the organization master （組織マスタ）:
// list, create and edit. Organizations carry a 団体コード
// (organizations.code, the 全国地方公共団体コード, UNIQUE).
//
// The organizations table has no disabled flag, so — unlike user
// accounts (U-06) — there is deliberately no disable/delete here:
// an organization's cases and accounts stay attached to it. All
// operations are written to the audit log.

// adminListOrgs serves GET /admin/orgs.
func (srv *Server) adminListOrgs(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	orgs, err := srv.store.ListOrganizationSummaries()
	if err != nil {
		fail(w, http.StatusInternalServerError, "組織一覧の取得に失敗しました")
		return
	}
	srv.render(w, r, "admin_orgs.html", "組織管理", adminOrgsData{Orgs: orgs})
}

type adminOrgsData struct {
	Orgs []store.OrganizationSummary
}

// adminOrgFormData backs the shared create/edit form template.
type adminOrgFormData struct {
	Heading string
	Action  string // form POST URL
	Error   string
	Name    string
	Code    string
}

// adminNewOrgForm serves GET /admin/orgs/new.
func (srv *Server) adminNewOrgForm(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	srv.render(w, r, "admin_org_form.html", "組織を作成", adminOrgFormData{
		Heading: "組織を作成",
		Action:  "/admin/orgs",
	})
}

// validateOrgForm applies the create/edit shared validation.
// excludeID is the organization being edited (0 on create); its own
// current code does not count as a duplicate.
func (srv *Server) validateOrgForm(name, code string, excludeID int64) string {
	switch {
	case name == "":
		return "組織名を入力してください"
	case code == "":
		return "団体コードを入力してください"
	}
	if other, err := srv.store.GetOrganizationByCode(code); err == nil && other.ID != excludeID {
		return "この団体コードは既に使われています"
	}
	return ""
}

// adminCreateOrg handles POST /admin/orgs.
func (srv *Server) adminCreateOrg(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	actor := currentUser(r)
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	form := adminOrgFormData{
		Heading: "組織を作成",
		Action:  "/admin/orgs",
		Name:    strings.TrimSpace(r.FormValue("name")),
		Code:    strings.TrimSpace(r.FormValue("code")),
	}
	if msg := srv.validateOrgForm(form.Name, form.Code, 0); msg != "" {
		form.Error = msg
		srv.render(w, r, "admin_org_form.html", "組織を作成", form)
		return
	}
	id, err := srv.store.CreateOrganization(form.Name, form.Code)
	if err != nil {
		form.Error = "組織の作成に失敗しました（この団体コードは既に使われている可能性があります）"
		srv.render(w, r, "admin_org_form.html", "組織を作成", form)
		return
	}
	_ = srv.store.Audit(actor.ID, "admin.org_create", "organization", id,
		fmt.Sprintf("組織を作成（%s／%s）", form.Name, form.Code))
	http.Redirect(w, r, "/admin/orgs", http.StatusSeeOther)
}

// adminTargetOrg loads the {id} path parameter's organization.
func (srv *Server) adminTargetOrg(w http.ResponseWriter, r *http.Request) (model.Organization, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		fail(w, http.StatusBadRequest, "組織IDが不正です")
		return model.Organization{}, false
	}
	org, err := srv.store.GetOrganization(id)
	if err != nil {
		fail(w, http.StatusNotFound, "組織が見つかりません")
		return model.Organization{}, false
	}
	return org, true
}

// adminEditOrgForm serves GET /admin/orgs/{id}/edit.
func (srv *Server) adminEditOrgForm(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	org, ok := srv.adminTargetOrg(w, r)
	if !ok {
		return
	}
	srv.render(w, r, "admin_org_form.html", "組織を編集", adminOrgFormData{
		Heading: "組織を編集",
		Action:  fmt.Sprintf("/admin/orgs/%d", org.ID),
		Name:    org.Name,
		Code:    org.Code,
	})
}

// adminUpdateOrg handles POST /admin/orgs/{id}.
func (srv *Server) adminUpdateOrg(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	actor := currentUser(r)
	org, ok := srv.adminTargetOrg(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	form := adminOrgFormData{
		Heading: "組織を編集",
		Action:  fmt.Sprintf("/admin/orgs/%d", org.ID),
		Name:    strings.TrimSpace(r.FormValue("name")),
		Code:    strings.TrimSpace(r.FormValue("code")),
	}
	if msg := srv.validateOrgForm(form.Name, form.Code, org.ID); msg != "" {
		form.Error = msg
		srv.render(w, r, "admin_org_form.html", "組織を編集", form)
		return
	}
	if err := srv.store.UpdateOrganization(org.ID, form.Name, form.Code); err != nil {
		form.Error = "組織の更新に失敗しました（この団体コードは既に使われている可能性があります）"
		srv.render(w, r, "admin_org_form.html", "組織を編集", form)
		return
	}
	var changes []string
	if form.Name != org.Name {
		changes = append(changes, fmt.Sprintf("組織名：%s→%s", org.Name, form.Name))
	}
	if form.Code != org.Code {
		changes = append(changes, fmt.Sprintf("団体コード：%s→%s", org.Code, form.Code))
	}
	detail := "組織を編集（変更なし）"
	if len(changes) > 0 {
		detail = "組織を編集（" + strings.Join(changes, "／") + "）"
	}
	_ = srv.store.Audit(actor.ID, "admin.org_update", "organization", org.ID, detail)
	http.Redirect(w, r, "/admin/orgs", http.StatusSeeOther)
}
