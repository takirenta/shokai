package web

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Case creation from a table (the store owns parsing, planning and
// the transaction in internal/store/bulk_cases.go). The screens and
// the preview hand-off mirror the bulk reference table: the bytes
// stay server-side behind a single-use token bound to the user and
// the session for fifteen minutes, and applying re-plans them
// inside the transaction.

type bulkCaseData struct {
	Stage   string // "upload", "preview", "result"
	Error   string
	Columns string
	Token   string
	Plan    store.BulkCasePlan
	Table   string // pasted table, kept for fixing on the preview
}

func (srv *Server) renderBulkCases(w http.ResponseWriter, r *http.Request, d bulkCaseData) {
	noStore(w) // previews carry unissued case titles and request texts
	d.Columns = store.BulkCaseColumns()
	srv.render(w, r, "bulk_cases.html", "表から下書き案件を作成", d)
}

func (srv *Server) bulkCaseForm(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	srv.renderBulkCases(w, r, bulkCaseData{Stage: "upload"})
}

func (srv *Server) bulkCasePreviewPage(w http.ResponseWriter, r *http.Request, data []byte, pasted string, plan store.BulkCasePlan, errMsg string) {
	d := bulkCaseData{Stage: "preview", Error: errMsg, Plan: plan, Table: pasted}
	if !plan.HasErrors() {
		token, err := srv.imports.put(importPreview{
			kind: "bulk_cases", actorID: currentUser(r).ID, session: sessionID(r),
			data: data, pasted: pasted, fingerprint: plan.Fingerprint()})
		if err != nil {
			fail(w, http.StatusInternalServerError, "プレビューの保存に失敗しました")
			return
		}
		d.Token = token
	}
	srv.renderBulkCases(w, r, d)
}

// bulkCasePreview handles POST /bulk-cases/preview: a pasted table
// or one uploaded CSV/TSV file, 2 MiB either way (the whole-request
// limit is in middleware.go), the same limits as the bulk reference
// table.
func (srv *Server) bulkCasePreview(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	var data []byte
	pasted := ""
	if r.MultipartForm != nil && len(r.MultipartForm.File["file"]) > 0 &&
		r.MultipartForm.File["file"][0].Filename != "" {
		f, _, err := r.FormFile("file")
		if err != nil {
			fail(w, http.StatusBadRequest, "ファイルの読み込みに失敗しました")
			return
		}
		defer f.Close()
		data, err = io.ReadAll(io.LimitReader(f, maxImportFileBytes+1))
		if err != nil || len(data) > maxImportFileBytes {
			fail(w, http.StatusRequestEntityTooLarge, "ファイルは2MBまでです。何も作成していません")
			return
		}
	} else {
		pasted = r.FormValue("table")
		data = []byte(pasted)
		if len(data) > maxImportFileBytes {
			fail(w, http.StatusRequestEntityTooLarge, "貼り付けは2MBまでです。何も作成していません")
			return
		}
		if strings.TrimSpace(string(data)) == "" {
			srv.renderBulkCases(w, r, bulkCaseData{Stage: "upload",
				Error: "表を貼り付けるか、CSV・TSVファイルを選んでください"})
			return
		}
	}
	plan, err := srv.store.PreviewBulkCases(data, currentUser(r))
	if err != nil {
		fail(w, http.StatusInternalServerError, "表の確認に失敗しました。何も作成していません")
		return
	}
	srv.bulkCasePreviewPage(w, r, data, pasted, plan, "")
}

// bulkCaseApply handles POST /bulk-cases/apply. The token is
// single-use: it is taken before the store runs, so a double submit
// finds no preview and creates nothing twice. A later re-upload of
// the same table is a new decision, and its preview carries the
// duplicate warnings.
func (srv *Server) bulkCaseApply(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	actor := currentUser(r)
	preview, ok := srv.imports.take(r.FormValue("token"), "bulk_cases", actor.ID, sessionID(r))
	if !ok {
		srv.renderBulkCases(w, r, bulkCaseData{Stage: "upload",
			Error: "プレビューの有効期限が切れたか、すでに使われています。表を入れ直してください（作成済みの下書きと重なる行には警告が出ます）"})
		return
	}
	plan, err := srv.store.ApplyBulkCases(preview.data, actor, preview.fingerprint)
	switch {
	case errors.Is(err, store.ErrImportStale):
		srv.bulkCasePreviewPage(w, r, preview.data, preview.pasted, plan,
			"プレビューのあとに部署・利用者・自部署の案件が変わりました。いまの状態で出し直したので、確認してから作成してください")
	case errors.Is(err, store.ErrImportInvalid):
		srv.bulkCasePreviewPage(w, r, preview.data, preview.pasted, plan,
			"いまの状態では作成できません。エラーを確認してください。何も作成していません")
	case err != nil:
		fail(w, http.StatusInternalServerError, "下書きの作成に失敗しました。何も作成していません")
	default:
		srv.renderBulkCases(w, r, bulkCaseData{Stage: "result", Plan: plan})
	}
}
