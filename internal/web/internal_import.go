package web

import (
	"errors"
	"net/http"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Internal-unit CSV screens. The upload keeps its long-standing
// address, but POSTing it now only previews: the bytes stay
// server-side behind a random token bound to the administrator and
// the session (accounts_import.go), and the apply takes that token
// exactly once. The store re-parses and re-validates the bytes in
// one transaction, so neither the preview page nor a database that
// moved under it is trusted.

type internalImportData struct {
	Stage   string // "upload", "preview", "result"
	Error   string
	Columns string
	Token   string
	Plan    store.InternalUnitImportPlan
}

func (srv *Server) renderInternalImport(w http.ResponseWriter, r *http.Request, d internalImportData) {
	noStore(w)
	d.Columns = store.InternalUnitCSVColumns()
	srv.render(w, r, "admin_internal_import.html", "部署CSV取り込み", d)
}

// adminInternalImportForm serves GET /admin/orgs/import.
func (srv *Server) adminInternalImportForm(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	srv.renderInternalImport(w, r, internalImportData{Stage: "upload"})
}

func (srv *Server) internalImportPreview(w http.ResponseWriter, r *http.Request, data []byte, plan store.InternalUnitImportPlan, errMsg string) {
	d := internalImportData{Stage: "preview", Error: errMsg, Plan: plan}
	if !plan.HasErrors() {
		token, err := srv.imports.put(importPreview{
			kind: "internal_units", actorID: currentUser(r).ID, session: sessionID(r),
			data: data, fingerprint: plan.Fingerprint()})
		if err != nil {
			fail(w, http.StatusInternalServerError, "プレビューの保存に失敗しました")
			return
		}
		d.Token = token
	}
	srv.renderInternalImport(w, r, d)
}

// adminInternalImportPreview handles POST /admin/orgs/import.
func (srv *Server) adminInternalImportPreview(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	data, ok := readImportUpload(w, r)
	if !ok {
		return
	}
	plan, err := srv.store.PreviewInternalUnitImport(data, currentUser(r).ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "CSVの確認に失敗しました")
		return
	}
	srv.internalImportPreview(w, r, data, plan, "")
}

// adminInternalImportApply handles POST /admin/orgs/import/apply.
func (srv *Server) adminInternalImportApply(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	actor := currentUser(r)
	// take, not get: one preview applies at most once, even when the
	// button is pressed twice. A stale or newly invalid diff is
	// previewed again from the same server-held bytes below.
	preview, ok := srv.imports.take(r.FormValue("token"), "internal_units", actor.ID, sessionID(r))
	if !ok {
		srv.renderInternalImport(w, r, internalImportData{Stage: "upload",
			Error: "プレビューの有効期限が切れたか、見つかりません。CSVを選び直してください"})
		return
	}
	plan, err := srv.store.ApplyInternalUnitImport(preview.data, actor.ID, preview.fingerprint)
	switch {
	case errors.Is(err, store.ErrImportStale):
		srv.internalImportPreview(w, r, preview.data, plan,
			"プレビューのあとに部署が変わりました。いまの状態との差分を出し直したので、確認してから取り込んでください")
	case errors.Is(err, store.ErrImportInvalid):
		srv.internalImportPreview(w, r, preview.data, plan, "いまの状態では取り込めません。エラーを確認してください")
	case err != nil:
		fail(w, http.StatusInternalServerError, "取り込みに失敗しました。何も変更していません")
	default:
		srv.renderInternalImport(w, r, internalImportData{Stage: "result", Plan: plan})
	}
}
