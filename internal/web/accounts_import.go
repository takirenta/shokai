package web

import (
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Admin CSV imports: users, and the external counterparty master.
// The store owns parsing, diffing and the transaction
// (internal/store/accounts_import.go); this file owns the screens
// and the preview hand-off.
//
// The uploaded bytes never round-trip through the browser. A preview
// keeps them server-side behind a random token bound to the
// administrator and the session, for fifteen minutes; the apply
// form carries only that token and the watcher decisions. There is
// no hidden diff to tamper with, and even the token is not trusted
// for content: the store re-parses and re-validates the bytes and
// refuses when the fresh diff differs from the previewed one.

const (
	maxImportFileBytes = 2 << 20 // 2 MiB of CSV is thousands of people
	importPreviewTTL   = 15 * time.Minute
)

// The whole-request limit for these uploads (2 MiB plus framing,
// applied and parsed before CSRF checking reads the body) lives
// with the other body limits in middleware.go.

type importPreview struct {
	kind        string // "users" or "external"
	actorID     int64
	session     string
	data        []byte
	pasted      string // the pasted table, when it was pasted (bulk screens)
	fingerprint string
	expires     time.Time
}

type importPreviews struct {
	mu sync.Mutex
	m  map[string]importPreview
}

func (p *importPreviews) put(v importPreview) (string, error) {
	token, err := store.RandomToken()
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[string]importPreview{}
	}
	now := time.Now()
	for k, old := range p.m {
		if now.After(old.expires) || (old.actorID == v.actorID && old.kind == v.kind) {
			delete(p.m, k)
		}
	}
	for len(p.m) >= 64 { // a handful of administrators; drop the oldest
		oldest, first := "", true
		for k, old := range p.m {
			if first || old.expires.Before(p.m[oldest].expires) {
				oldest, first = k, false
			}
		}
		delete(p.m, oldest)
	}
	v.expires = now.Add(importPreviewTTL)
	p.m[token] = v
	return token, nil
}

func (p *importPreviews) get(token, kind string, actorID int64, session string) (importPreview, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	v, ok := p.m[token]
	if !ok || v.kind != kind || v.actorID != actorID || v.session != session || time.Now().After(v.expires) {
		return importPreview{}, false
	}
	return v, true
}

// take is get plus removal in one lock: a single-use preview, so
// two applies of the same token can never both proceed.
func (p *importPreviews) take(token, kind string, actorID int64, session string) (importPreview, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	v, ok := p.m[token]
	if !ok || v.kind != kind || v.actorID != actorID || v.session != session || time.Now().After(v.expires) {
		return importPreview{}, false
	}
	delete(p.m, token)
	return v, true
}

func (p *importPreviews) drop(token string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.m, token)
}

// readImportUpload returns the CSV bytes of the "file" part.
func readImportUpload(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if err := r.ParseMultipartForm(maxImportFileBytes); err != nil {
		fail(w, http.StatusBadRequest, "CSVの読み込みに失敗しました（2MBまで）")
		return nil, false
	}
	f, _, err := r.FormFile("file")
	if err != nil {
		fail(w, http.StatusBadRequest, "CSVファイルを選んでください")
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxImportFileBytes+1))
	if err != nil || len(data) > maxImportFileBytes {
		fail(w, http.StatusRequestEntityTooLarge, "CSVファイルは2MBまでです")
		return nil, false
	}
	return data, true
}

func noStore(w http.ResponseWriter) {
	// Previews name people; the user result carries initial
	// passwords once. Neither belongs in a cache.
	w.Header().Set("Cache-Control", "no-store")
}

// --- Users ---------------------------------------------------------------

type userImportData struct {
	Stage   string // "upload", "preview", "result"
	Error   string
	Columns string
	Token   string
	Plan    store.UserImportPlan
	Issued  []store.IssuedAccount
	// Derived in renderUserImport, never stored: Summary is the
	// preview's personnel-transfer reading of Plan, Sheets the
	// issued accounts grouped for printing in this one response.
	Summary             userImportSummary
	Sheets              []issuedUnitSheet
	InitialPasswordDays int
	PublicURL           string // operator-configured origin only, for the slips
}

// userImportSummary counts a plan the way a personnel transfer is
// checked. The action counts partition the rows; the change counts
// overlap (one person can move unit, change role and be deactivated
// in a single row) and cover only rows that could be applied, so an
// error row's half-read flags never inflate them.
type userImportSummary struct {
	Rows           int
	New            int
	Update         int
	Deactivate     int
	Unchanged      int
	ErrorRows      int
	FileErrors     int
	UnitChanges    int
	RoleChanges    int
	Reactivations  int // disabled -> enabled; the old password stays
	WatcherChoices int // unit changes still needing a keep/remove answer
}

func summarizeUserImport(plan store.UserImportPlan) userImportSummary {
	d := userImportSummary{Rows: len(plan.Rows), FileErrors: len(plan.FileErrors)}
	for _, row := range plan.Rows {
		switch row.Action {
		case store.ImportNew:
			d.New++
		case store.ImportUpdate:
			d.Update++
		case store.ImportDeactivate:
			d.Deactivate++
		case store.ImportUnchanged:
			d.Unchanged++
		case store.ImportError:
			d.ErrorRows++
			continue
		}
		if row.UnitChanged {
			d.UnitChanges++
		}
		if row.RoleChanged {
			d.RoleChanges++
		}
		if row.StatusChanged && row.Active {
			d.Reactivations++
		}
		if row.NeedsWatcherChoice {
			d.WatcherChoices++
		}
	}
	return d
}

// issuedUnitSheet is one unit's initial-password slips. The
// plaintext is grouped, never copied anywhere else: the result
// page prints these slips instead of a table plus slips, so each
// password appears exactly once in the one no-store response, and
// there is no download, URL or log line carrying it.
type issuedUnitSheet struct {
	UnitName string
	Accounts []store.IssuedAccount
}

func groupIssuedByUnit(issued []store.IssuedAccount) []issuedUnitSheet {
	byUnit := map[string][]store.IssuedAccount{}
	for _, a := range issued {
		byUnit[a.UnitName] = append(byUnit[a.UnitName], a)
	}
	names := make([]string, 0, len(byUnit))
	for name := range byUnit {
		names = append(names, name)
	}
	sort.Strings(names)
	sheets := make([]issuedUnitSheet, 0, len(names))
	for _, name := range names {
		accounts := byUnit[name]
		sort.Slice(accounts, func(i, j int) bool {
			if accounts[i].Name != accounts[j].Name {
				return accounts[i].Name < accounts[j].Name
			}
			return accounts[i].LoginID < accounts[j].LoginID
		})
		sheets = append(sheets, issuedUnitSheet{UnitName: name, Accounts: accounts})
	}
	return sheets
}

func (srv *Server) renderUserImport(w http.ResponseWriter, r *http.Request, d userImportData) {
	noStore(w)
	d.Columns = store.UserCSVColumns()
	d.Summary = summarizeUserImport(d.Plan)
	d.Sheets = groupIssuedByUnit(d.Issued)
	d.InitialPasswordDays = int(store.InitialPasswordTTL.Hours() / 24)
	d.PublicURL = srv.deployment.PublicURL
	srv.render(w, r, "admin_user_import.html", "利用者CSV取り込み", d)
}

// adminUserImportForm serves GET /admin/users/import.
func (srv *Server) adminUserImportForm(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	srv.renderUserImport(w, r, userImportData{Stage: "upload"})
}

func (srv *Server) userImportPreview(w http.ResponseWriter, r *http.Request, data []byte, plan store.UserImportPlan, errMsg string, actions map[int]string) {
	for i := range plan.Rows {
		plan.Rows[i].WatcherAction = actions[plan.Rows[i].Line]
	}
	d := userImportData{Stage: "preview", Error: errMsg, Plan: plan}
	if !plan.HasErrors() {
		token, err := srv.imports.put(importPreview{
			kind: "users", actorID: currentUser(r).ID, session: sessionID(r),
			data: data, fingerprint: plan.Fingerprint()})
		if err != nil {
			fail(w, http.StatusInternalServerError, "プレビューの保存に失敗しました")
			return
		}
		d.Token = token
	}
	srv.renderUserImport(w, r, d)
}

// adminUserImportPreview handles POST /admin/users/import/preview.
func (srv *Server) adminUserImportPreview(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	data, ok := readImportUpload(w, r)
	if !ok {
		return
	}
	plan, err := srv.store.PreviewUserImport(data, currentUser(r).ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "CSVの確認に失敗しました")
		return
	}
	srv.userImportPreview(w, r, data, plan, "", nil)
}

// adminUserImportApply handles POST /admin/users/import/apply.
func (srv *Server) adminUserImportApply(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	actor := currentUser(r)
	token := r.FormValue("token")
	preview, ok := srv.imports.get(token, "users", actor.ID, sessionID(r))
	if !ok {
		srv.renderUserImport(w, r, userImportData{Stage: "upload",
			Error: "プレビューの有効期限が切れたか、見つかりません。CSVを選び直してください"})
		return
	}
	actions := map[int]string{}
	for key, values := range r.Form {
		if line, found := strings.CutPrefix(key, "watcher_"); found && len(values) > 0 {
			if n, err := strconv.Atoi(line); err == nil {
				actions[n] = values[0]
			}
		}
	}
	result, err := srv.store.ApplyUserImport(preview.data, actor.ID, preview.fingerprint, actions)
	switch {
	case errors.Is(err, store.ErrImportWatcherChoice):
		srv.userImportPreview(w, r, preview.data, result.Plan,
			"所属部署が変わる利用者について、関係者の登録を維持するか外すかをすべて選んでください", actions)
	case errors.Is(err, store.ErrImportStale):
		srv.imports.drop(token)
		srv.userImportPreview(w, r, preview.data, result.Plan,
			"プレビューのあとに利用者や部署が変わりました。いまの状態との差分を出し直したので、確認してから取り込んでください", actions)
	case errors.Is(err, store.ErrImportInvalid):
		srv.imports.drop(token)
		srv.userImportPreview(w, r, preview.data, result.Plan,
			"いまの状態では取り込めません。エラーを確認してください", actions)
	case err != nil:
		fail(w, http.StatusInternalServerError, "取り込みに失敗しました。何も変更していません")
	default:
		srv.imports.drop(token)
		srv.renderUserImport(w, r, userImportData{Stage: "result", Plan: result.Plan, Issued: result.Issued})
	}
}

// --- External counterparties ----------------------------------------------

type externalImportData struct {
	Stage   string
	Error   string
	Columns string
	Token   string
	Plan    store.ExternalImportPlan
}

func (srv *Server) renderExternalImport(w http.ResponseWriter, r *http.Request, d externalImportData) {
	noStore(w)
	d.Columns = store.ExternalCSVColumns()
	srv.render(w, r, "admin_external_import.html", "外部組織CSV取り込み", d)
}

// adminExternalImportForm serves GET /admin/orgs/external/import.
func (srv *Server) adminExternalImportForm(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	srv.renderExternalImport(w, r, externalImportData{Stage: "upload"})
}

func (srv *Server) externalImportPreview(w http.ResponseWriter, r *http.Request, data []byte, plan store.ExternalImportPlan, errMsg string) {
	d := externalImportData{Stage: "preview", Error: errMsg, Plan: plan}
	if !plan.HasErrors() {
		token, err := srv.imports.put(importPreview{
			kind: "external", actorID: currentUser(r).ID, session: sessionID(r),
			data: data, fingerprint: plan.Fingerprint()})
		if err != nil {
			fail(w, http.StatusInternalServerError, "プレビューの保存に失敗しました")
			return
		}
		d.Token = token
	}
	srv.renderExternalImport(w, r, d)
}

// adminExternalImportPreview handles POST /admin/orgs/external/import/preview.
func (srv *Server) adminExternalImportPreview(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	data, ok := readImportUpload(w, r)
	if !ok {
		return
	}
	plan, err := srv.store.PreviewExternalImport(data, currentUser(r).ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "CSVの確認に失敗しました")
		return
	}
	srv.externalImportPreview(w, r, data, plan, "")
}

// adminExternalImportApply handles POST /admin/orgs/external/import/apply.
func (srv *Server) adminExternalImportApply(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	actor := currentUser(r)
	token := r.FormValue("token")
	preview, ok := srv.imports.get(token, "external", actor.ID, sessionID(r))
	if !ok {
		srv.renderExternalImport(w, r, externalImportData{Stage: "upload",
			Error: "プレビューの有効期限が切れたか、見つかりません。CSVを選び直してください"})
		return
	}
	plan, err := srv.store.ApplyExternalImport(preview.data, actor.ID, preview.fingerprint)
	switch {
	case errors.Is(err, store.ErrImportStale):
		srv.imports.drop(token)
		srv.externalImportPreview(w, r, preview.data, plan,
			"プレビューのあとに外部組織が変わりました。いまの状態との差分を出し直したので、確認してから取り込んでください")
	case errors.Is(err, store.ErrImportInvalid):
		srv.imports.drop(token)
		srv.externalImportPreview(w, r, preview.data, plan, "いまの状態では取り込めません。エラーを確認してください")
	case err != nil:
		fail(w, http.StatusInternalServerError, "取り込みに失敗しました。何も変更していません")
	default:
		srv.imports.drop(token)
		srv.renderExternalImport(w, r, externalImportData{Stage: "result", Plan: plan})
	}
}
