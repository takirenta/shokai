package web

import (
	"encoding/csv"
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
// Deactivating an internal unit is not this form's work: it goes
// through the restructuring preview (restructuring.go), where a
// successor, open work, watchers and children are decided. A
// rename keeps its former name (0020). All operations are written
// to the audit log.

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
	data := adminOrgsData{Orgs: orgs}
	for _, o := range orgs {
		if o.Kind == model.OrgKindExternal {
			data.External = append(data.External, o)
		} else {
			data.Internal = append(data.Internal, o)
		}
	}
	srv.render(w, r, "admin_orgs.html", "部署・外部組織管理", data)
}

type adminOrgsData struct{ Orgs, Internal, External []store.OrganizationSummary }

// adminOrgFormData backs the shared create/edit form template.
type adminOrgFormData struct {
	Heading   string
	Action    string // form POST URL
	Error     string
	Name      string
	Code      string
	Kind      string
	ParentID  int64
	SortOrder int
	Active    bool
	Parents   []model.Organization
	// One recorded contact set, external rows only (0017).
	ContactName, ContactDepartment, ContactEmail, ContactPhone string
	ID                                                         int64
	SuccessorName                                              string
	FormerNames                                                []model.OrganizationNameHistory
}

// adminNewOrgForm serves GET /admin/orgs/new.
func (srv *Server) adminNewOrgForm(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	kind := r.URL.Query().Get("kind")
	srv.render(w, r, "admin_org_form.html", "部署・外部組織を作成", srv.orgForm(adminOrgFormData{Heading: "部署・外部組織を作成", Action: "/admin/orgs", Kind: kind, Active: true}))
}

// validateOrgForm applies the create/edit shared validation.
// excludeID is the organization being edited (0 on create); its own
// current code does not count as a duplicate.
func (srv *Server) validateOrgForm(name, code string, excludeID int64) string {
	return srv.validateOrgFields(adminOrgFormData{Name: name, Code: code}, excludeID)
}

func (srv *Server) validateOrgFields(form adminOrgFormData, excludeID int64) string {
	name, code := form.Name, form.Code
	if form.Kind == model.OrgKindExternal && form.ContactEmail != "" && !strings.Contains(form.ContactEmail, "@") {
		return "連絡先メールアドレスの形を確認してください（記録のみで、送信はしません）"
	}
	switch {
	case name == "":
		return "組織名を入力してください"
	case code == "":
		return "コードを入力してください"
	}
	if other, err := srv.store.GetOrganizationByCode(code); err == nil && other.ID != excludeID {
		return "このコードは既に使われています"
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
	form := srv.orgForm(parseOrgForm(r, adminOrgFormData{Heading: "部署・外部組織を作成", Action: "/admin/orgs"}))
	if msg := srv.validateOrgFields(form, 0); msg != "" {
		form.Error = msg
		srv.render(w, r, "admin_org_form.html", "組織を作成", form)
		return
	}
	id, err := srv.store.CreateOrganizationFull(form.organization(0))
	if err != nil {
		form.Error = "作成に失敗しました。コードの重複、親部署、循環を確認してください"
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
	former, _ := srv.store.ListOrganizationNameHistory(org.ID)
	srv.render(w, r, "admin_org_form.html", "部署・外部組織を編集", srv.orgForm(adminOrgFormData{Heading: "部署・外部組織を編集", Action: fmt.Sprintf("/admin/orgs/%d", org.ID), Name: org.Name, Code: org.Code, Kind: org.Kind, ParentID: org.ParentID, SortOrder: org.SortOrder, Active: org.Active, ContactName: org.ContactName, ContactDepartment: org.ContactDepartment, ContactEmail: org.ContactEmail, ContactPhone: org.ContactPhone, ID: org.ID, SuccessorName: org.SuccessorName, FormerNames: former}))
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
	form := srv.orgForm(parseOrgForm(r, adminOrgFormData{Heading: "部署・外部組織を編集", Action: fmt.Sprintf("/admin/orgs/%d", org.ID)}))
	form.ID, form.SuccessorName = org.ID, org.SuccessorName
	form.FormerNames, _ = srv.store.ListOrganizationNameHistory(org.ID)
	if org.Kind == model.OrgKindInternal && org.Active && !form.Active {
		form.Error = "部署の廃止はこの画面ではできません。「組織改編・廃止」から、後継部署と開いている案件・利用者の扱いを確認して行ってください"
		srv.render(w, r, "admin_org_form.html", "組織を編集", form)
		return
	}
	if msg := srv.validateOrgFields(form, org.ID); msg != "" {
		form.Error = msg
		srv.render(w, r, "admin_org_form.html", "組織を編集", form)
		return
	}
	if err := srv.store.UpdateOrganizationFullBy(actor.ID, form.organization(org.ID)); err != nil {
		form.Error = "更新に失敗しました。コードの重複、親部署、循環、アカウントの有無を確認してください"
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
	if o := form.organization(org.ID); o.ContactName != org.ContactName || o.ContactDepartment != org.ContactDepartment ||
		o.ContactEmail != org.ContactEmail || o.ContactPhone != org.ContactPhone {
		changes = append(changes, "連絡先を変更")
	}
	detail := "組織を編集（変更なし）"
	if len(changes) > 0 {
		detail = "組織を編集（" + strings.Join(changes, "／") + "）"
	}
	_ = srv.store.Audit(actor.ID, "admin.org_update", "organization", org.ID, detail)
	http.Redirect(w, r, "/admin/orgs", http.StatusSeeOther)
}

func (srv *Server) orgForm(f adminOrgFormData) adminOrgFormData {
	orgs, _ := srv.store.ListOrganizations()
	for _, o := range orgs {
		if o.Kind == model.OrgKindInternal {
			f.Parents = append(f.Parents, o)
		}
	}
	if f.Kind == "" {
		f.Kind = model.OrgKindInternal
	}
	return f
}
func parseOrgForm(r *http.Request, f adminOrgFormData) adminOrgFormData {
	f.Name = strings.TrimSpace(r.FormValue("name"))
	f.Code = strings.TrimSpace(r.FormValue("code"))
	f.Kind = r.FormValue("kind")
	if f.Kind == "" {
		f.Kind = model.OrgKindInternal
	}
	f.ParentID, _ = strconv.ParseInt(r.FormValue("parent_id"), 10, 64)
	if f.Kind == model.OrgKindExternal {
		f.ParentID = 0
	}
	f.SortOrder, _ = strconv.Atoi(r.FormValue("sort_order"))
	f.Active = r.FormValue("active") != "" || r.FormValue("kind") == ""
	f.ContactName = strings.TrimSpace(r.FormValue("contact_name"))
	f.ContactDepartment = strings.TrimSpace(r.FormValue("contact_department"))
	f.ContactEmail = strings.TrimSpace(r.FormValue("contact_email"))
	f.ContactPhone = strings.TrimSpace(r.FormValue("contact_phone"))
	return f
}

// organization is the form as a store row. Contacts belong to
// external counterparties only, so an internal unit never carries
// one whatever the form sent.
func (f adminOrgFormData) organization(id int64) model.Organization {
	o := model.Organization{ID: id, Name: f.Name, Code: f.Code, Kind: f.Kind,
		ParentID: f.ParentID, SortOrder: f.SortOrder, Active: f.Active}
	if f.Kind == model.OrgKindExternal {
		o.ContactName, o.ContactDepartment = f.ContactName, f.ContactDepartment
		o.ContactEmail, o.ContactPhone = f.ContactEmail, f.ContactPhone
	}
	return o
}

func (srv *Server) adminImportUnits(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	if err := r.ParseMultipartForm(2 << 20); err != nil {
		fail(w, 400, "CSVの読み込みに失敗しました")
		return
	}
	f, _, err := r.FormFile("file")
	if err != nil {
		fail(w, 400, "CSVファイルを選んでください")
		return
	}
	defer f.Close()
	records, err := csv.NewReader(f).ReadAll()
	if err != nil || len(records) < 2 || len(records) > 5001 {
		fail(w, 400, "CSVの形式が正しくありません")
		return
	}
	var rows []store.InternalUnitImport
	for i, rec := range records {
		if i == 0 {
			continue
		}
		if len(rec) < 5 || len(rec) > 32 {
			fail(w, 400, "列は code,name,parent_code,sort_order,active です")
			return
		}
		order, _ := strconv.Atoi(strings.TrimSpace(rec[3]))
		active := strings.TrimSpace(rec[4])
		rows = append(rows, store.InternalUnitImport{Code: strings.TrimSpace(rec[0]), Name: strings.TrimSpace(rec[1]), ParentCode: strings.TrimSpace(rec[2]), SortOrder: order, Active: active == "1" || strings.EqualFold(active, "true")})
	}
	n, err := srv.store.ImportInternalUnitsBy(currentUser(r).ID, rows)
	if err != nil {
		fail(w, 400, "部署CSVを取り込めません。コード・親部署・循環を確認してください。既存部署の廃止はCSVではできません（組織改編・廃止の画面から行ってください）")
		return
	}
	_ = srv.store.Audit(currentUser(r).ID, "admin.org_import", "organization", 0, fmt.Sprintf("部署CSVを%d件取り込み", n))
	http.Redirect(w, r, "/admin/orgs", 303)
}
