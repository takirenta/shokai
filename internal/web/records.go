package web

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Auditable records (0022), web side: the filterable audit log, the
// final external submission, and the per-recipient exception
// deadline. Ledger only — Shokai sends nothing and fetches nothing.

// --- Audit log ---------------------------------------------------------

const auditPageSize = 100

type auditData struct {
	Entries []model.AuditEntry
	Total   int
	Page    int
	Pages   int
	From    string
	To      string
	ActorID int64
	CaseUID string
	Action  string
	Users   []model.User
	Actions []string
	Query   string // filter query without page, for links
	Error   string
}

// parseAuditFilter reads the filter form. Dates are Japanese dates,
// inclusive; the store bounds are RFC3339. A case UID resolves to an
// ID alone — the audit screen joins no case and shows no title
// beyond what an audit detail already said when it was written.
func (srv *Server) parseAuditFilter(r *http.Request) (store.AuditFilter, auditData, string) {
	q := r.URL.Query()
	d := auditData{From: q.Get("from"), To: q.Get("to"), CaseUID: strings.TrimSpace(q.Get("case")), Action: q.Get("action")}
	u := currentUser(r)
	f := store.AuditFilter{Action: d.Action, ViewerOrgID: u.OrgID, ViewerUserID: u.ID}
	if d.From != "" {
		t, err := time.ParseInLocation("2006-01-02", d.From, jst)
		if err != nil {
			return f, d, "開始日が不正です"
		}
		f.From = t.UTC().Format(time.RFC3339)
	}
	if d.To != "" {
		t, err := time.ParseInLocation("2006-01-02", d.To, jst)
		if err != nil {
			return f, d, "終了日が不正です"
		}
		f.To = t.AddDate(0, 0, 1).UTC().Format(time.RFC3339) // inclusive day
	}
	d.ActorID, _ = strconv.ParseInt(q.Get("actor"), 10, 64)
	f.ActorID = d.ActorID
	if d.CaseUID != "" {
		id, err := srv.store.CaseIDByUIDVisible(d.CaseUID, u.OrgID, u.ID)
		if err != nil || id == 0 {
			return f, d, "そのUID・案件IDの案件はありません"
		}
		f.CaseID = id
	}
	v := url.Values{}
	for k, val := range map[string]string{"from": d.From, "to": d.To, "case": d.CaseUID, "action": d.Action} {
		if val != "" {
			v.Set(k, val)
		}
	}
	if d.ActorID > 0 {
		v.Set("actor", fmt.Sprint(d.ActorID))
	}
	d.Query = v.Encode()
	return f, d, ""
}

func (srv *Server) auditLog(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	f, d, problem := srv.parseAuditFilter(r)
	d.Users, _ = srv.store.ListUsers()
	d.Actions, _ = srv.store.ListAuditActions(currentUser(r).OrgID, currentUser(r).ID)
	d.Page = 1
	if problem != "" {
		d.Error = problem
		srv.render(w, r, "audit.html", "監査ログ", d)
		return
	}
	if p, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil && p > 0 {
		d.Page = p
	}
	entries, total, err := srv.store.ListAuditFiltered(f, auditPageSize, (d.Page-1)*auditPageSize)
	if err != nil {
		fail(w, http.StatusInternalServerError, "監査ログの取得に失敗しました")
		return
	}
	d.Entries, d.Total = srv.sanitizeAuditEntries(entries), total
	d.Pages = (total + auditPageSize - 1) / auditPageSize
	if d.Pages == 0 {
		d.Pages = 1
	}
	srv.render(w, r, "audit.html", "監査ログ", d)
}

func (srv *Server) auditCSV(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	f, _, problem := srv.parseAuditFilter(r)
	if problem != "" {
		fail(w, http.StatusBadRequest, problem)
		return
	}
	entries, _, err := srv.store.ListAuditFiltered(f, 0, 0)
	if err != nil {
		fail(w, http.StatusInternalServerError, "監査ログの取得に失敗しました")
		return
	}
	entries = srv.sanitizeAuditEntries(entries)
	rows := [][]string{{"ID", "日時（日本時間）", "操作ユーザーID", "操作ユーザー", "操作", "対象種別", "対象ID", "送信元IP", "詳細"}}
	for _, e := range entries {
		rows = append(rows, []string{fmt.Sprint(e.ID), e.CreatedAt.In(jst).Format("2006-01-02 15:04:05"),
			fmt.Sprint(e.ActorUserID), e.ActorName, e.Action, e.EntityType, fmt.Sprint(e.EntityID), e.SourceIP, e.Detail})
	}
	_ = srv.store.Audit(currentUser(r).ID, "export.audit_csv", "export", 0,
		fmt.Sprintf("監査ログCSVをエクスポート（%d件）", len(entries)))
	writeCSVDownload(w, r, "shokai-audit.csv", rows)
}

// --- Final external submission -----------------------------------------

// finalSubmissionView is what one viewer may see of a version: the
// fact (when, method, number) for every case viewer, the contents
// only for the consolidating unit.
type finalSubmissionView struct {
	model.FinalSubmission
	CanSeeContents bool
}

func finalViews(c model.Case, all []model.FinalSubmission, user model.User) []finalSubmissionView {
	owner := caseOwnedByOrg(c, nil, user.OrgID)
	out := make([]finalSubmissionView, 0, len(all))
	for _, v := range all {
		if !owner {
			v.Files, v.Links, v.Note = nil, nil, ""
		}
		out = append(out, finalSubmissionView{v, owner})
	}
	return out
}

// recordFinalSubmission records a sending that already happened
// outside Shokai. Consolidating unit, external incoming only, and
// allowed on a terminal case too: the record is usually made after
// the case is marked 提出済. A cancelled case was never sent.
func (srv *Server) recordFinalSubmission(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	id, _ := pathID(r, "id")
	user := currentUser(r)
	c, err := srv.store.GetCaseInvolved(id, user.OrgID)
	if err != nil || !caseOwnedByOrg(c, nil, user.OrgID) || c.Kind != model.CaseKindExternalIncoming {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	if c.Status == model.CaseCancelled {
		fail(w, http.StatusBadRequest, "中止・無効の案件に最終提出は記録できません")
		return
	}
	_ = r.ParseMultipartForm(8 << 20)
	_ = r.ParseForm()
	expectedVersion, verr := strconv.Atoi(r.FormValue("expected_final_version"))
	if verr != nil || expectedVersion < 0 {
		fail(w, http.StatusConflict, "最終提出の状況が変わっています。画面を再読み込みしてください。何も記録していません")
		return
	}
	submittedAt, err := parseReceivedAt(r.FormValue("submitted_at"))
	if err != nil {
		fail(w, http.StatusBadRequest, "実際に提出した日時を入力してください")
		return
	}
	if submittedAt.After(time.Now().Add(5 * time.Minute)) {
		fail(w, http.StatusBadRequest, "提出日時が未来になっています（Shokaiは送信しません。送った後で記録してください）")
		return
	}
	method := r.FormValue("method")
	if !model.ValidFinalMethod(method) {
		fail(w, http.StatusBadRequest, "提出方法を選んでください")
		return
	}
	refs, err := parseExternalReferences(r)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if !c.AllowsFileUpload() && r.MultipartForm != nil {
		for _, headers := range r.MultipartForm.File {
			if len(presentUploads(headers)) > 0 {
				fail(w, http.StatusBadRequest, "この案件は既存経路で受け渡し、Shokaiには参照だけを記録します。最終提出ファイルの実体は受け付けません")
				return
			}
		}
	}
	var links []model.FinalSubmissionLink
	for _, ref := range refs {
		links = append(links, model.FinalSubmissionLink{ExternalFileReference: ref})
	}
	var headers int
	var files []model.FinalSubmissionFile
	var savedPaths []string
	cleanup := func() {
		for _, p := range savedPaths {
			_ = os.Remove(p)
		}
	}
	if r.MultipartForm != nil {
		hs := presentUploads(r.MultipartForm.File["files"])
		headers = len(hs)
		if headers > maxUploadFilesPerRequest {
			fail(w, http.StatusBadRequest, "1回に登録できるファイルは10件までです")
			return
		}
		for _, h := range hs {
			saved, err := srv.saveUploadedFile(id, h)
			if err != nil {
				cleanup()
				fail(w, http.StatusBadRequest, err.Error())
				return
			}
			savedPaths = append(savedPaths, saved.Path)
			files = append(files, model.FinalSubmissionFile{FileName: saved.FileName,
				ContentType: saved.ContentType, Size: saved.Size, StorageName: saved.StorageName, SHA256: saved.SHA256})
		}
	}
	if len(files) == 0 && len(links) == 0 {
		cleanup()
		fail(w, http.StatusBadRequest, "実際に提出したファイルの外部参照を記録してください（アップロード例外案件では実体でも可）")
		return
	}
	_, err = srv.store.CreateFinalSubmissionGuardedAudited(id, user.ID, submittedAt, method,
		strings.TrimSpace(r.FormValue("doc_number")), strings.TrimSpace(r.FormValue("note")), files, links, expectedVersion,
		func(v model.FinalSubmission) store.AuditRecord {
			// Generic about contents, like every case-history entry: the
			// history is readable by watchers and recipient units.
			return store.AuditRecord{ActorID: user.ID, Action: "case.final_submission", EntityType: "case", EntityID: id,
				Detail: fmt.Sprintf("外部への最終提出を記録（第%d版）。%sに%sで提出%s",
					v.Version, submittedAt.In(jst).Format("2006-01-02 15:04"), model.FinalMethodLabel(method),
					map[bool]string{true: "、文書・依頼番号：" + v.DocNumber, false: ""}[v.DocNumber != ""])}
		})
	if err != nil {
		cleanup()
		if errors.Is(err, store.ErrStaleState) || errors.Is(err, store.ErrRecipientNotEditable) || errors.Is(err, store.ErrCaseArchived) {
			fail(w, http.StatusConflict, "最終提出が既に記録されているか、案件の状況が変わっています。二重には記録していません。画面を再読み込みして、最新の版を確認してください")
			return
		}
		fail(w, http.StatusInternalServerError, "最終提出の記録に失敗しました")
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", id), http.StatusSeeOther)
}

func (srv *Server) downloadFinalFile(w http.ResponseWriter, r *http.Request) {
	caseID, _ := pathID(r, "id")
	fid, _ := pathID(r, "fid")
	user := currentUser(r)
	c, err := srv.store.GetCaseVisible(caseID, user.OrgID, user.ID)
	if err != nil || !caseOwnedByOrg(c, nil, user.OrgID) {
		fail(w, 404, "最終提出ファイルが見つかりません")
		return
	}
	f, err := srv.store.GetFinalSubmissionFile(fid)
	if err != nil || f.CaseID != caseID || f.IsHidden() {
		fail(w, 404, "最終提出ファイルが見つかりません")
		return
	}
	body, err := os.Open(srv.store.AttachmentFilePath(caseID, f.StorageName))
	if err != nil {
		fail(w, 404, "最終提出ファイルが見つかりません")
		return
	}
	defer body.Close()
	ct := f.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", `attachment; filename="final-submission"; filename*=UTF-8''`+url.PathEscape(f.FileName))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if err := srv.store.Audit(user.ID, "final_submission.download", "case", caseID,
		fmt.Sprintf("最終提出ファイル（第%d版）をダウンロード", f.Version)); err != nil {
		fail(w, http.StatusInternalServerError, "監査ログを記録できないためダウンロードしません")
		return
	}
	_, _ = io.Copy(w, body)
}

// --- Per-recipient exception deadline -----------------------------------

func (srv *Server) setRecipientDeadline(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	caseID, _ := pathID(r, "id")
	rid, _ := pathID(r, "rid")
	user := currentUser(r)
	c, err := srv.store.GetCaseInvolved(caseID, user.OrgID)
	if err != nil || !caseOwnedByOrg(c, nil, user.OrgID) {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	rec, err := srv.store.GetRecipient(rid)
	if err != nil || rec.CaseID != caseID {
		fail(w, http.StatusNotFound, "宛先が見つかりません")
		return
	}
	if c.IsTerminal() {
		fail(w, http.StatusBadRequest, "締切・提出済み・中止・無効の案件の期限は変更できません")
		return
	}
	_ = r.ParseForm()
	date, clock, reason := r.FormValue("deadline_override"), r.FormValue("deadline_override_time"), strings.TrimSpace(r.FormValue("reason"))
	if r.FormValue("clear") != "" {
		date = ""
	}
	if date != "" && (!model.ValidDate(date) || !model.ValidClock(clock) || reason == "") {
		fail(w, http.StatusBadRequest, "例外期限には日付と理由が必要です（時刻は任意）")
		return
	}
	if err := srv.store.SetRecipientDeadlineOverride(rid, user.ID, date, clock, reason); err != nil {
		fail(w, http.StatusBadRequest, "例外期限の記録に失敗しました")
		return
	}
	detail := fmt.Sprintf("%s の例外期限を取り消し（案件の期限に戻ります）", rec.OrgName)
	if date != "" {
		detail = fmt.Sprintf("%s に例外期限 %s を記録（理由：%s）。案件の期限は変わりません",
			rec.OrgName, model.DeadlineText(date, clock), reason)
	}
	_ = srv.store.Audit(user.ID, "recipient.deadline_override", "case", caseID, detail)
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
}

// visibleFormSubmissions applies the submitted-content rule to form
// versions: consolidating unit and the submitting unit. Current
// submitted values stay case-visible in the aggregation as before;
// the version history and correction reasons do not.
func visibleFormSubmissions(c model.Case, recipients []model.Recipient, all []model.FormSubmission, user model.User) map[int64][]model.FormSubmission {
	allowed := map[int64]bool{}
	for _, r := range recipients {
		allowed[r.ID] = canSeeSubmission(c, r, user)
	}
	out := map[int64][]model.FormSubmission{}
	for _, v := range all {
		if allowed[v.CaseRecipientID] {
			out[v.CaseRecipientID] = append(out[v.CaseRecipientID], v)
		}
	}
	return out
}

// Aggregation scopes (0022). The default is completed recipients
// only: a total an auditor is handed must not silently contain
// unchecked, returned or excepted rows. "all" is every row that
// currently stands submitted (answered + reviewing + done);
// returned rows are in neither — their latest version was sent
// back — and exceptions are in neither, as before.
const (
	aggregateDone = "done"
	aggregateAll  = "all"
)

func aggregationIncluded(scope, status string) bool {
	if scope == aggregateAll {
		return status == model.RecipientAnswered || status == model.RecipientReviewing || status == model.RecipientDone
	}
	return status == model.RecipientDone
}
