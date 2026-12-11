package web

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Bulk recording of existing-route submission references (the store
// owns parsing, planning and the transaction in
// internal/store/bulk_references.go). This file owns the screens
// and the preview hand-off: the pasted or uploaded bytes stay
// server-side behind a single-use token bound to the user and the
// session for fifteen minutes, exactly as the account imports keep
// theirs, and applying re-plans them inside the transaction.

type bulkReferenceData struct {
	Stage     string // "upload", "preview", "result"
	Error     string
	Columns   string
	Token     string
	Plan      store.BulkReferencePlan
	Table     string // pasted table, kept for fixing on the preview
	CaseUID   string // scoped entry from the quick-record jump
	CaseTitle string
	Prefill   string
}

func (srv *Server) renderBulkReferences(w http.ResponseWriter, r *http.Request, d bulkReferenceData) {
	noStore(w) // previews carry submitted filenames and locations
	d.Columns = store.BulkReferenceColumns()
	if d.Prefill == "" {
		d.Prefill = d.Columns + "\n"
	}
	srv.render(w, r, "bulk_references.html", "提出参照の一括記録", d)
}

// bulkReferenceForm serves GET /bulk-references. A ?case=UID entry
// (the quick-record jump for a consolidator with several open rows)
// is validated like any case access: malformed, nonexistent,
// invisible, not the consolidating unit's and form cases all answer
// the same 404.
func (srv *Server) bulkReferenceForm(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	d := bulkReferenceData{Stage: "upload"}
	if uid := strings.TrimSpace(r.URL.Query().Get("case")); uid != "" {
		user := currentUser(r)
		c, err := srv.store.GetCaseVisibleByUID(uid, user.OrgID, user.ID)
		if err != nil || !caseOwnedByOrg(c, nil, user.OrgID) || c.IsForm() {
			fail(w, http.StatusNotFound, "案件が見つかりません")
			return
		}
		d.CaseUID, d.CaseTitle = c.UID(), c.Title
		d.Prefill = store.BulkReferenceColumns() + "\n" + c.UID() + ","
	}
	srv.renderBulkReferences(w, r, d)
}

func (srv *Server) bulkReferencePreviewPage(w http.ResponseWriter, r *http.Request, data []byte, pasted string, plan store.BulkReferencePlan, errMsg string) {
	d := bulkReferenceData{Stage: "preview", Error: errMsg, Plan: plan, Table: pasted}
	if !plan.HasErrors() {
		token, err := srv.imports.put(importPreview{
			kind: "bulk_references", actorID: currentUser(r).ID, session: sessionID(r),
			data: data, pasted: pasted, fingerprint: plan.Fingerprint()})
		if err != nil {
			fail(w, http.StatusInternalServerError, "プレビューの保存に失敗しました")
			return
		}
		d.Token = token
	}
	srv.renderBulkReferences(w, r, d)
}

// bulkReferencePreview handles POST /bulk-references/preview: a
// pasted table or one uploaded CSV/TSV file, 2 MiB either way (the
// whole-request limit is in middleware.go).
func (srv *Server) bulkReferencePreview(w http.ResponseWriter, r *http.Request) {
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
			fail(w, http.StatusRequestEntityTooLarge, "ファイルは2MBまでです。何も記録していません")
			return
		}
	} else {
		pasted = r.FormValue("table")
		data = []byte(pasted)
		if len(data) > maxImportFileBytes {
			fail(w, http.StatusRequestEntityTooLarge, "貼り付けは2MBまでです。何も記録していません")
			return
		}
		if strings.TrimSpace(string(data)) == "" {
			srv.renderBulkReferences(w, r, bulkReferenceData{Stage: "upload",
				Error: "表を貼り付けるか、CSV・TSVファイルを選んでください"})
			return
		}
	}
	plan, err := srv.store.PreviewBulkReferences(data, currentUser(r))
	if err != nil {
		fail(w, http.StatusInternalServerError, "表の確認に失敗しました。何も記録していません")
		return
	}
	srv.bulkReferencePreviewPage(w, r, data, pasted, plan, "")
}

// bulkReferenceApply handles POST /bulk-references/apply. The token
// is single-use: it is taken before the store runs, so a double
// submit finds no preview, and content idempotency in the store
// covers a later re-upload of the same table.
func (srv *Server) bulkReferenceApply(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	actor := currentUser(r)
	preview, ok := srv.imports.take(r.FormValue("token"), "bulk_references", actor.ID, sessionID(r))
	if !ok {
		srv.renderBulkReferences(w, r, bulkReferenceData{Stage: "upload",
			Error: "プレビューの有効期限が切れたか、すでに使われています。表を入れ直してください（記録済みの受領は二重に記録されません）"})
		return
	}
	plan, err := srv.store.ApplyBulkReferences(preview.data, actor, preview.fingerprint)
	switch {
	case errors.Is(err, store.ErrImportStale):
		srv.bulkReferencePreviewPage(w, r, preview.data, preview.pasted, plan,
			"プレビューのあとに案件や提出が変わりました。いまの状態で出し直したので、確認してから記録してください")
	case errors.Is(err, store.ErrImportInvalid):
		srv.bulkReferencePreviewPage(w, r, preview.data, preview.pasted, plan,
			"いまの状態では記録できません。エラーを確認してください。何も記録していません")
	case err != nil:
		fail(w, http.StatusInternalServerError, "一括記録に失敗しました。何も記録していません")
	default:
		srv.renderBulkReferences(w, r, bulkReferenceData{Stage: "result", Plan: plan})
	}
}
