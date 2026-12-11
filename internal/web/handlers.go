package web

import (
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"shokai/internal/model"
	"shokai/internal/store"
)

func pathID(r *http.Request, name string) (int64, error) {
	return strconv.ParseInt(r.PathValue(name), 10, 64)
}

// --- Case list ---------------------------------------------------------

// statusOption is one selectable case status in the list filter.
// Statuses belong to a direction's workflow, so the filter form
// groups them by direction.
type statusOption struct {
	Value string
	Label string
}

// caseView is a case row/card plus whether the current user may
// duplicate it (C-01) — the flag drives the 複写 entry points on
// the list, board and detail pages (J-07).
type caseView struct {
	model.Case
	Duplicable bool
}

// duplicable reports whether user may duplicate case c: they need
// the case-create permission （管理者／発照会担当） and their unit must
// own the case. A legacy external-outgoing record is never
// duplicable (nor next-editioned, which shares this flag): Phase 1
// creates only internal-consolidation cases, internal- or
// external-origin, so legacy data may be finished but not spawned.
// Ownership decides it alone: the list and dashboard once loaded
// every case the unit receives to answer this, thousands of rows
// for a flag that never read them (load test).
func duplicable(user model.User, c model.Case) bool {
	if !hasRole(user, model.RoleAdmin, model.RoleStaff) || c.Kind == model.CaseKindExternalOutgoing {
		return false
	}
	return caseOwnedByOrg(c, nil, user.OrgID)
}

func caseViews(user model.User, cases []model.Case) []caseView {
	out := make([]caseView, len(cases))
	for i, c := range cases {
		out[i] = caseView{Case: c, Duplicable: duplicable(user, c)}
	}
	return out
}

type caseListData struct {
	Cases     []caseView
	Direction string
	// Filter is the condition set currently applied (S-01); the
	// filter form and the save-filter form are rendered from it.
	Filter store.CaseFilter
	// Statuses lists every selectable status, grouped in the
	// template by direction.
	OutgoingStatuses []statusOption
	IncomingStatuses []statusOption
	// SavedFilters are the filters the user may apply: their own
	// plus their organization's shared ones (J-04).
	SavedFilters  []store.SavedFilter
	CurrentUserID int64
	// Paging is the counted page the rows came from; the list
	// states the total instead of rendering five years at once.
	Paging caseListPaging
	// InternalUnits are offered as the consolidating unit,
	// Organizations (external records included) as a recipient.
	// Abolished units stay in both, marked: their closed cases are
	// exactly what a five-year search is for.
	InternalUnits []model.Organization
	Organizations []model.Organization
	// DetailedOpen unfolds the detailed filters when one is set;
	// HiddenConditions names the dashboard conditions that have no
	// field on this screen, so a short list is never a mystery.
	DetailedOpen     bool
	HiddenConditions []string
	CSVURL           string
	CSVSJISURL       string
}

func statusOptions(direction string) []statusOption {
	var statuses []string
	if direction == model.DirectionOutgoing {
		statuses = []string{model.CaseDraft, model.CaseSent, model.CaseClosed, model.CaseCancelled}
	} else {
		statuses = []string{model.CaseNotStarted, model.CaseInProgress, model.CaseInReview, model.CaseAnswered, model.CaseCancelled}
	}
	out := make([]statusOption, len(statuses))
	for i, st := range statuses {
		out[i] = statusOption{Value: st, Label: model.CaseStatusLabel(direction, st)}
	}
	return out
}

func (srv *Server) listCases(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	f := caseFilterFromValues(r.URL.Query())
	if store.ValidateSearchQuery(f.Query) != nil {
		fail(w, http.StatusBadRequest, "検索語が長すぎます（500文字・8語まで）")
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	found, err := srv.store.SearchCasesPage(f, user.OrgID, user.ID, page, store.CaseListPerPage)
	if err != nil {
		fail(w, http.StatusInternalServerError, "案件一覧の取得に失敗しました")
		return
	}
	saved, err := srv.store.ListSavedFilters(user.ID, user.OrgID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "保存済みフィルタの取得に失敗しました")
		return
	}
	orgs, err := srv.store.ListOrganizations()
	if err != nil {
		fail(w, http.StatusInternalServerError, "組織一覧の取得に失敗しました")
		return
	}
	data := caseListData{
		Cases:            caseViews(user, found.Cases),
		Direction:        f.Direction,
		Filter:           f,
		OutgoingStatuses: statusOptions(model.DirectionOutgoing),
		IncomingStatuses: statusOptions(model.DirectionIncoming),
		SavedFilters:     saved,
		CurrentUserID:    user.ID,
		Paging:           makeCaseListPaging(f, found),
		Organizations:    orgs,
	}
	for _, o := range orgs {
		if o.Kind == model.OrgKindInternal {
			data.InternalUnits = append(data.InternalUnits, o)
		}
	}
	data.DetailedOpen = f.Status != "" || f.OwnerUserID > 0 || f.Deadline != "" ||
		f.OwnerOrgID > 0 || f.RecipientOrgID > 0 || f.DeadlineFrom != "" || f.DeadlineTo != "" ||
		f.IncludeUndated || f.OpenOnly || f.Archived != "" || f.Review
	if f.Direction != "" {
		// The stored direction is a workflow, not a case concept:
		// outgoing covers internal-origin and the legacy records.
		label := "起点：組織内／旧記録"
		if f.Direction == model.DirectionIncoming {
			label = "起点：外部"
		}
		data.HiddenConditions = append(data.HiddenConditions, "区分："+label)
	}
	if f.Waiting {
		data.HiddenConditions = append(data.HiddenConditions, "自部署の対応待ち")
	}
	if f.Mine {
		data.HiddenConditions = append(data.HiddenConditions, "自分の担当案件")
	}
	if f.Consolidating {
		data.HiddenConditions = append(data.HiddenConditions, "自部署が取りまとめる案件")
	}
	if f.SoonDays > 0 {
		data.HiddenConditions = append(data.HiddenConditions, fmt.Sprintf("期限間近は%d日以内", f.SoonDays))
	}
	csvValues := caseFilterValues(f)
	csvValues.Set("filtered", "1")
	data.CSVURL = "/export/cases.csv?" + csvValues.Encode()
	csvValues.Set("enc", "sjis")
	data.CSVSJISURL = "/export/cases.csv?" + csvValues.Encode()
	srv.render(w, r, "cases.html", "案件一覧", data)
}

// --- Board (Kanban) ------------------------------------------------------

type boardColumn struct {
	Status string
	Label  string
	Cases  []caseView
	// Total is every visible case of this kind and status, counted
	// in SQL; Cases is at most store.BoardPerColumn of them.
	// ListURL is the case list filtered to exactly this column.
	Total   int
	ListURL string
}

// HasMore reports whether the column holds cases the board did not
// render.
func (c boardColumn) HasMore() bool { return c.Total > len(c.Cases) }

type boardData struct {
	Direction string
	Kind      string
	Columns   []boardColumn
}

// board renders cases as cards in status columns, Jira-board style.
// Columns follow the workflow of the selected direction. Each
// column is its own counted, SQL-bounded query (the newest
// store.BoardPerColumn of that kind and status, the same visibility
// scope and newest-first order as the case list), never the whole
// five-year set sliced in memory; a column with more states its
// total and links to the case list filtered to exactly it, where
// paging, search and the keyboard already work. The cards keep
// their data-kbd-item markers, so keyboard movement walks what is
// rendered, in column order.
func (srv *Server) board(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	if kind != model.CaseKindExternalIncoming && kind != model.CaseKindExternalOutgoing {
		kind = model.CaseKindInternal
		if r.URL.Query().Get("direction") == model.DirectionIncoming {
			kind = model.CaseKindExternalIncoming
		}
	}
	dir := model.DirectionForKind(kind)
	user := currentUser(r)
	var statuses []string
	if dir == model.DirectionOutgoing {
		statuses = []string{model.CaseDraft, model.CaseSent, model.CaseClosed, model.CaseCancelled}
	} else {
		statuses = []string{model.CaseNotStarted, model.CaseInProgress, model.CaseInReview, model.CaseAnswered, model.CaseCancelled}
	}
	cols := make([]boardColumn, len(statuses))
	for i, st := range statuses {
		f := store.CaseFilter{Kind: kind, Status: st}
		found, err := srv.store.SearchCasesPage(f, user.OrgID, user.ID, 1, store.BoardPerColumn)
		if err != nil {
			fail(w, http.StatusInternalServerError, "案件一覧の取得に失敗しました")
			return
		}
		cols[i] = boardColumn{Status: st, Label: model.CaseStatusLabel(dir, st),
			Cases: caseViews(user, found.Cases), Total: found.Total, ListURL: caseListURL(f)}
	}
	srv.render(w, r, "board.html", "状態別ボード", boardData{Direction: dir, Kind: kind, Columns: cols})
}

// --- Create case ---------------------------------------------------------

type newCaseData struct {
	Organizations []model.Organization
	InternalUnits []model.Organization
	ExternalOrgs  []model.Organization
	Kind          string
	CurrentOrgID  int64
	// OrgUsers are the current user's own organization's users,
	// offered for the 担当者・承認者（記録のみ） selects (C-02).
	OrgUsers []model.User
	// RecipientOptions / RecipientLabel are the one recipient
	// picker of the selected origin: always internal units (own
	// unit excluded for internal-origin, included for
	// external-origin). Computed here so the template has a
	// single picker instead of three near-copies.
	RecipientOptions []model.Organization
	RecipientLabel   string
	Error            string
	Form             formValues
	CreationToken    string // one-time token against a double submit
}

const legacyOutgoingRefused = "旧・外部への発照会（記録）は新規作成できません。案件は「起点：組織内」か「起点：外部」で作成してください（担当先は組織内部署だけです）。既存の旧記録はそのまま閲覧・完結・アーカイブできます"

func (srv *Server) newCaseForm(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	if r.URL.Query().Get("kind") == model.CaseKindExternalOutgoing {
		fail(w, http.StatusBadRequest, legacyOutgoingRefused)
		return
	}
	orgs, err := srv.store.ListOrganizations()
	if err != nil {
		fail(w, http.StatusInternalServerError, "組織一覧の取得に失敗しました")
		return
	}
	users, _ := srv.store.ListUsers()
	srv.render(w, r, "case_new.html", "案件を作成", makeNewCaseData(orgs, users, currentUser(r), r.URL.Query().Get("kind"), ""))
}

// createdAttachmentKind is the one kind the creation form applies
// to every file riding along (default: current template, which is
// what creation files usually are). A mixed set is reclassified on
// the case page; per-file selects at creation would be a form
// nobody fills in honestly.
func createdAttachmentKind(r *http.Request) string {
	if k := r.FormValue("attachment_kind"); model.ValidAttachmentKind(k) {
		return k
	}
	return model.AttachmentTemplate
}

func (srv *Server) createCase(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	// The create form is multipart (template/original files ride
	// along), but plain urlencoded posts keep working: CSRF
	// checking has already parsed a multipart body when there is
	// one (r.FormValue in auth.go), and ParseForm covers the rest.
	_ = r.ParseMultipartForm(8 << 20)
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	user := currentUser(r)

	kind := r.FormValue("kind")
	if kind == "" { // compatibility with old forms/tests
		if r.FormValue("direction") == model.DirectionIncoming {
			kind = model.CaseKindExternalIncoming
		} else {
			kind = model.CaseKindInternal
		}
	}
	if kind == model.CaseKindExternalOutgoing {
		// Refused outright, never silently converted to another
		// origin: the posted parties would not mean the same thing.
		// The store refuses it too.
		fail(w, http.StatusBadRequest, legacyOutgoingRefused)
		return
	}
	if kind != model.CaseKindInternal && kind != model.CaseKindExternalIncoming {
		fail(w, http.StatusBadRequest, "不正な案件種類です")
		return
	}
	direction := model.DirectionForKind(kind)
	// again re-renders the creation screen with the typing kept.
	// status 0 keeps the 200 the form errors always carried.
	again := func(status int, msg string) {
		orgs, _ := srv.store.ListOrganizations()
		users, _ := srv.store.ListUsers()
		if r.MultipartForm != nil && len(presentUploads(r.MultipartForm.File["template_files"])) > 0 {
			msg += "。選んでいたファイルはブラウザの仕様で選択を戻せないため、選び直してください"
		}
		data := makeNewCaseData(orgs, users, user, kind, msg)
		if tok := r.FormValue("creation_token"); tok != "" {
			data.CreationToken = tok // the same request, corrected
		}
		data.Form = postedForm(r)
		srv.renderStatus(w, r, status, "case_new.html", "案件を作成", data)
	}
	title := strings.TrimSpace(r.FormValue("title"))
	if title == "" {
		again(0, "件名は必須です")
		return
	}

	// Sender: for outgoing cases the sender is the current user's
	// organization; for incoming cases it is the organization that
	// sent the inquiry to us.
	senderOrg := user.OrgID
	status := model.CaseSent
	if direction == model.DirectionIncoming {
		// The sender is never guessed. The form's select starts
		// blank (a preselected first external organization is how
		// an inquiry gets filed under whoever sorts first), and
		// the server refuses a blank or malformed choice too, so
		// a post that skips the screen cannot fall back to the
		// creator's own unit or any other default.
		id, err := strconv.ParseInt(r.FormValue("sender_org_id"), 10, 64)
		if err != nil || id <= 0 {
			again(http.StatusBadRequest, "発出元の外部組織を選んでください。案件は作成されていません")
			return
		}
		senderOrg = id
		status = model.CaseNotStarted
	} else if r.FormValue("as_draft") != "" {
		status = model.CaseDraft
	}

	// Questions: the form provides a fixed number of rows; empty rows
	// are skipped. Definition settings (Q-02/Q-03) ride along via
	// parseQuestionFields; an invalid definition is a form error.
	var questions []model.Question
	for i := 1; i <= 5; i++ {
		if strings.TrimSpace(r.FormValue(fmt.Sprintf("q%d_label", i))) == "" {
			continue
		}
		q, defErr := parseQuestionFields(r, fmt.Sprintf("q%d", i))
		if defErr != "" {
			again(0, fmt.Sprintf("調査項目%d：%s", i, defErr))
			return
		}
		questions = append(questions, q)
	}

	responseMethod := r.FormValue("response_method")
	if responseMethod == "" {
		responseMethod = model.ResponseFile
		if len(questions) > 0 { // old forms/tests
			responseMethod = model.ResponseForm
		}
	}
	if responseMethod != model.ResponseFile && responseMethod != model.ResponseForm {
		again(http.StatusBadRequest, "不正な回答方法です")
		return
	}
	if responseMethod == model.ResponseFile {
		questions = nil
	} else if len(questions) == 0 {
		again(0, "画面入力の場合は調査項目を1つ以上入力してください")
		return
	}

	// Recipients: for outgoing cases, the checked organizations; for
	// incoming cases, our own organization is the sole recipient.
	var recipients []int64
	for _, v := range r.Form["recipient_org_id"] {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil && id > 0 {
			recipients = append(recipients, id)
		}
	}
	if kind == model.CaseKindExternalIncoming && len(recipients) == 0 && r.FormValue("kind") == "" {
		recipients = []int64{user.OrgID}
	}
	if err := srv.store.ValidateCaseParties(kind, senderOrg, user.OrgID, recipients, nil); err != nil {
		again(0, "案件種類に対して発出元・担当部署・宛先の組み合わせが正しくありません。有効な相手を1つ以上選んでください")
		return
	}

	// C-02 fields: 担当者・承認者 are chosen from the creator's own
	// organization (default: the creator as 担当者， no 承認者）.
	// 発出日 is taken from the form — for an incoming case it is
	// the sender's issue date as printed on the inquiry document —
	// and an outgoing case created already-issued without one is
	// stamped with today.
	ownerID := user.ID
	if v := r.FormValue("owner_user_id"); v != "" {
		ownerID = parseOrgUserID(srv, v, user.OrgID, user.ID)
	}
	approverID := parseOrgUserID(srv, r.FormValue("approver_user_id"), user.OrgID, 0)
	sentDate := r.FormValue("sent_date")
	if direction == model.DirectionOutgoing && status == model.CaseSent && sentDate == "" {
		sentDate = time.Now().Format("2006-01-02")
	}

	// Template/original files attached at creation: every file is
	// policy-checked (count, size, extension, dangerous magic)
	// BEFORE the case exists, so a rejected file creates neither a
	// case nor orphan files. Only disk/database failures can still
	// happen afterwards; those are reported with the case URL.
	var templateFiles []*multipart.FileHeader
	if r.MultipartForm != nil {
		templateFiles = presentUploads(r.MultipartForm.File["template_files"])
	}
	if len(templateFiles) > maxUploadFilesPerRequest {
		again(http.StatusBadRequest, "案件作成時に添付できる様式・原本は10件までです。案件は作成されていません")
		return
	}
	for _, h := range templateFiles {
		if err := validateUploadedFile(h); err != nil {
			again(http.StatusBadRequest,
				fmt.Sprintf("様式・原本ファイル「%s」：%s。案件は作成されていません。ファイルを直してもう一度送信してください", h.Filename, err.Error()))
			return
		}
	}

	attachmentRefs, err := parseExternalReferences(r)
	if err != nil {
		again(http.StatusBadRequest, err.Error()+"。案件は作成されていません")
		return
	}
	fileHandoff := r.FormValue("file_handoff")
	if fileHandoff == "" {
		fileHandoff = model.FileHandoffReference
		if r.FormValue("links_allowed") == "0" {
			fileHandoff = model.FileHandoffUpload // old clients: files-only policy
		}
	}
	if !model.ValidFileHandoff(fileHandoff) {
		again(http.StatusBadRequest, "ファイルの受け渡し方針が不正です")
		return
	}
	if !model.ValidClock(r.FormValue("deadline_time")) || !model.ValidClock(r.FormValue("internal_deadline_time")) ||
		!model.ValidDate(r.FormValue("deadline")) || !model.ValidDate(r.FormValue("internal_deadline")) || !model.ValidDate(sentDate) {
		again(http.StatusBadRequest, "期限の日付・時刻が不正です")
		return
	}
	if !model.ValidCadence(r.FormValue("cadence")) {
		again(http.StatusBadRequest, "不正な定期区分です")
		return
	}
	// A deadline stays optional — some inquiries really have none
	// — but going live without one is a decision, not an oversight
	// to slide past. Issuing at creation and registering an
	// external-origin case (active at once, no draft) both need
	// the explicit confirmation when the primary deadline is
	// blank; a draft is never blocked, and its issuance asks then
	// (updateCaseStatus). An internal collection deadline alone
	// does not stand in for the external one.
	if status != model.CaseDraft && r.FormValue("deadline") == "" &&
		r.FormValue("no_deadline_confirm") != "1" {
		if kind == model.CaseKindExternalIncoming {
			again(http.StatusBadRequest, "外部への提出期限が空欄です。期限を入れるか、期限なしで登録することの確認にチェックしてください。案件は作成されていません")
		} else {
			again(http.StatusBadRequest, "回答期限が空欄です。期限を入れるか、期限なしで発出することの確認にチェックしてください（下書きならそのまま作成できます）。案件は作成されていません")
		}
		return
	}
	creationToken := r.FormValue("creation_token")
	if len(creationToken) > 128 {
		fail(w, http.StatusBadRequest, "作成フォームが不正です")
		return
	}
	caseID, created, err := srv.store.CreateCaseAuditedOnce(store.NewCase{
		Direction: direction, Kind: kind, OwnerOrgID: user.OrgID,
		Title:       title,
		Description: strings.TrimSpace(r.FormValue("description")),
		SenderOrgID: senderOrg,
		OwnerUserID: ownerID,
		Deadline:    r.FormValue("deadline"), InternalDeadline: r.FormValue("internal_deadline"),
		DeadlineTime: r.FormValue("deadline_time"), InternalDeadlineTime: r.FormValue("internal_deadline_time"),
		FileHandoff:  fileHandoff,
		Status:       status,
		Questions:    questions,
		RecipientOrg: recipients,

		Basis:          strings.TrimSpace(r.FormValue("basis")),
		DocNumber:      strings.TrimSpace(r.FormValue("doc_number")),
		SentDate:       sentDate,
		ApproverUserID: approverID,
		Cadence:        r.FormValue("cadence"), ResponseMethod: responseMethod,
	}, user.ID, fmt.Sprintf("%s案件「%s」を作成", model.CaseKindLabel(kind), title), creationToken)
	if err != nil {
		fail(w, http.StatusInternalServerError, "案件の作成に失敗しました")
		return
	}
	if !created {
		// A double click or a retried POST of the same form: the
		// first request made the case, attached its files and sent
		// its notices. Land on that case, do none of it again.
		http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
		return
	}
	if err := srv.attachCreatedCaseReferences(caseID, user.ID, createdAttachmentKind(r), attachmentRefs); err != nil {
		fail(w, http.StatusInternalServerError,
			fmt.Sprintf("案件は作成されました（/cases/%d）が、様式・原本の外部参照の登録に失敗しました：%s。案件詳細から登録し直してください", caseID, err.Error()))
		return
	}
	if err := srv.attachCreatedCaseFiles(caseID, user.ID, createdAttachmentKind(r), templateFiles); err != nil {
		// The case exists and is usable; the template set was
		// rolled back as a whole (see attachCreatedCaseFiles).
		// Notifications are skipped so recipients are not called
		// to a case whose templates are missing — the creator
		// attaches them from the detail page and contacts people
		// with the copy-ready text there.
		fail(w, http.StatusInternalServerError,
			fmt.Sprintf("案件は作成されました（/cases/%d）が、様式・原本の添付に失敗しました：%s。案件詳細から添付し直してください", caseID, err.Error()))
		return
	}
	// A case created already-sent is a 発出： notify each recipient
	// organization's workers (N-01). Drafts notify on the later
	// draft → sent transition (updateCaseStatus); incoming-case
	// registration is our own organization's intake and does not
	// notify.
	if (kind == model.CaseKindInternal && status == model.CaseSent) || kind == model.CaseKindExternalIncoming {
		if created, err := srv.store.GetCase(caseID); err == nil {
			srv.notifyCaseSent(created, user.ID)
		}
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
}

// noDeadlineConfirmData is the one confirmation screen for a case
// going live without a primary deadline on a path that has no
// form of its own to carry the checkbox: issuing a draft (the
// status form is a general transition picker) and duplicating an
// external-origin case (active at once). Creation and the
// next-edition preview carry the same confirmation inline. The
// deadline stays optional everywhere; only silence is refused.
type noDeadlineConfirmData struct {
	Case    model.Case
	Action  string
	Status  string // status transition to repeat, "" = not a transition
	Reason  string // reason already stated, carried through untouched
	Message string
	Button  string
}

func (srv *Server) confirmNoDeadline(w http.ResponseWriter, r *http.Request, data noDeadlineConfirmData) {
	srv.render(w, r, "no_deadline_confirm.html", "期限なしの確認", data)
}

// duplicateCase handles POST /cases/{id}/duplicate （案件の複写，
// C-01/C-04, J-07): the copy is created immediately as a draft in
// the direction's initial state and the user lands on its detail
// page. (The create form is not reused as a prefilled editor: it
// has a fixed five question rows, so prefilling could silently
// drop questions; the copy is faithful by construction instead.)
// Only the survey definition is inherited — questions and
// recipients; answers, comments, threads, reminders, watchers,
// history and attachments start empty (store.DuplicateCase).
func (srv *Server) duplicateCase(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseVisible(id, user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	// Same rule as the 複写 buttons (see duplicable): outgoing
	// cases are duplicated by their sender organization; incoming
	// cases by a recipient organization. Anything else is the same
	// 404 as an invisible case.
	if !caseOwnedByOrg(c, nil, user.OrgID) {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	if c.Kind == model.CaseKindExternalOutgoing {
		fail(w, http.StatusBadRequest, "旧・外部への発照会（記録）は複写できません。"+legacyOutgoingRefused)
		return
	}
	// An internal-origin copy is a draft and needs nothing here.
	// An external-origin copy is active the moment it exists, so
	// copying a deadline-less case asks first, exactly as
	// registering one by hand does.
	if c.Kind == model.CaseKindExternalIncoming && c.Deadline == "" &&
		r.FormValue("no_deadline_confirm") != "1" {
		srv.confirmNoDeadline(w, r, noDeadlineConfirmData{Case: c,
			Action:  fmt.Sprintf("/cases/%d/duplicate", id),
			Message: "この案件には外部への提出期限がありません。起点：外部の複写は下書きにならず、作成するとすぐ担当部署に見えます。何も作成していません。",
			Button:  "期限なしで複写する"})
		return
	}
	newID, err := srv.store.DuplicateCase(id, user.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "案件の複写に失敗しました")
		return
	}
	// The duplication is recorded on BOTH cases' histories: the
	// source shows where it was copied to, the copy shows where it
	// came from.
	_ = srv.store.Audit(user.ID, "case.duplicated", "case", id,
		"複写が作成されました")
	_ = srv.store.Audit(user.ID, "case.duplicated", "case", newID,
		"複写として作成されました")
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", newID), http.StatusSeeOther)
}

// --- Case detail -----------------------------------------------------------

// activityItem is one entry of the issue-style activity stream on
// the case detail page: either a user comment or an audit-log event,
// merged in chronological order.
type activityItem struct {
	Time  time.Time
	Actor string
	Kind  string // "comment" or "log"
	Text  string
	// Scope labels an assignment-thread post (M-02) with the
	// recipient organization it belongs to ("質疑：さくら市"). Empty
	// for case-level comments and log entries.
	Scope string
	// Ref is the report reference of a comment ("コメントID 12／
	// 案件ID 34"), so a reader can report a sensitive mistake to
	// the administrator without the administrator opening the case.
	Ref string
}

// threadSection is one recipient assignment's Q&A thread (M-02) as
// shown on the case detail page: the thread posts plus the post
// form. A section exists only for assignments whose thread the
// current user may see (sender organization, or that recipient
// organization — see store.ListThreadCommentsFor).
type threadSection struct {
	Recipient model.Recipient
	Comments  []model.Comment
}

type caseDetailData struct {
	Case      model.Case
	Questions []model.Question
	// QuestionGroups is Questions grouped under their section
	// headings (Q-03), for the detail page's rendering.
	QuestionGroups []questionGroup
	Recipients     []model.Recipient
	MyRecipient    *model.Recipient // recipient row for the current user's org, if any
	Activity       []activityItem

	// Watchers （関係者， C-09). WatcherCandidates is populated only
	// when the current user may manage watchers (see watchers.go).
	Watchers          []model.Watcher
	WatcherCandidates []model.WatcherCandidate
	CanManageWatchers bool

	// Threads holds the assignment Q&A threads (M-02) visible to
	// the current user, one section per recipient assignment.
	Threads []threadSection

	// Attachments are the case's live file attachments (C-05).
	// CanUpload follows the upload permission rule (involved
	// organization + non-viewer role; see attachments.go).
	Attachments []attachmentView
	CanUpload   bool
	// DeletedAttachments are the logically deleted rows THIS user
	// may restore (uploader, or an involved administrator); nobody
	// else learns they exist.
	DeletedAttachments []attachmentView

	// CanDuplicate drives the 複写 entry point on this page (J-07).
	CanDuplicate bool

	// Case editing (C-01/C-02) and deadline management (D-05):
	// CanEdit opens the edit screen (owning organization, pre-
	// issuance state), CanChangeDeadline shows the sender
	// organization's reasoned deadline-change form.
	CanEdit           bool
	CanChangeDeadline bool
	DeadlineChanges   []model.DeadlineChange
	// ExtensionRequests holds the requests visible to the current
	// user: all of them for the sender organization, only their
	// own for a recipient organization, none for watchers.
	ExtensionRequests []model.ExtensionRequest
	// PendingExtension marks recipient rows with an undecided
	// extension request (the filing form is hidden meanwhile).
	PendingExtension map[int64]bool
	Previous         *model.Case
	Next             *model.Case
	Editions         []model.Case
	// EditionsTotal counts the editions this user may read, never
	// the series; EditionsAll is the expanded table.
	EditionsTotal     int
	EditionsAll       bool
	LinkCandidates    []model.Case
	CanManagePeriodic bool
	// AssigneeCandidates are the enabled workers who may be named
	// as a recipient row's assignee from this page, grouped by unit:
	// every internal unit's for the consolidating unit, only the
	// viewer's own unit's for a recipient setting its own row.
	// Grouped here because the template otherwise walks every
	// worker for every row — 180 rows by 600 people on the page a
	// manager reloads all deadline day (load test). OwnerCandidates are the
	// consolidating unit's enabled workers. OwnerInvalid /
	// AssigneeInvalid mark a current holder who is no longer an
	// eligible candidate (disabled, moved away, viewer), so the
	// forms can show them as 要確認 instead of silently defaulting
	// to 未指定 (see handover_people.go).
	AssigneeCandidates map[int64][]model.User
	OwnerCandidates    []model.User
	OwnerInvalid       bool
	AssigneeInvalid    map[int64]bool
	CanWork            bool
	CanManageCase      bool
	Submissions        map[int64][]model.Submission
	LatestSubmissions  map[int64]*model.Submission
	// Handoff holds the copy-ready announcement/reminder texts,
	// set only for case managers (see handoff.go).
	Handoff *handoffTexts
	// RecipientCandidates are the organizations a manager may still
	// add to this issued case (see exceptions.go); nil otherwise.
	RecipientCandidates []model.Organization
	// Bulk lists (bulk.go), populated only for a manager of an open
	// case, each row already eligible for that one action.
	BulkReview, BulkComplete, BulkRemind []bulkRecipientView
	// CurrentTemplates are the live current templates a replacement
	// upload may supersede.
	CurrentTemplates []model.Attachment
	// FormerNames of the case's own organizations only (0020).
	FormerNames map[int64][]model.OrganizationNameHistory
	// 0022: final external submission versions (contents only for
	// the consolidating unit), and form versions per recipient
	// (consolidating + submitting unit only — correction reasons
	// are not case-public).
	FinalSubmissions []finalSubmissionView
	FinalVersion     int              // latest final-submission version shown
	RecipientStates  map[int64]string // review state token per row shown
	FormSubmissions  map[int64][]model.FormSubmission
	NowLocal         string
	// CanManageRetention is staff/admin of the consolidating unit
	// (0026), kept separate because CanManageCase goes false on an
	// archived case while retention controls must stay.
	CanManageRetention bool
	NextAction         *nextAction
	StatusOptions      []statusOption
	Form               formValues // empty; shared reference fields take one
}

func (srv *Server) caseDetail(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseVisible(id, user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	questions, err := srv.store.ListQuestions(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "調査項目の取得に失敗しました")
		return
	}
	recipients, err := srv.store.ListRecipients(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "宛先の取得に失敗しました")
		return
	}
	// Reminder stats （催促回数・最終催促日， D-03) are merged into
	// the recipient rows, together with whether the current user
	// may issue a reminder for each row (sender organization +
	// unanswered status; the role itself is enforced by the
	// remind handler).
	reminderStats, err := srv.store.RecipientReminderStats(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "催促記録の取得に失敗しました")
		return
	}
	for i := range recipients {
		if st, ok := reminderStats[recipients[i].ID]; ok {
			recipients[i].ReminderCount = st.Count
			recipients[i].LastRemindedAt = formatReminderDate(st.LastAt)
		}
		recipients[i].Remindable = caseOwnedByOrg(c, nil, user.OrgID) && c.IsOpenForWork() && remindableStatus(recipients[i].Status)
	}
	data := caseDetailData{Case: c, Questions: questions, QuestionGroups: groupQuestions(questions), Recipients: recipients}
	if histories, err := srv.store.OrganizationNameHistories(); err == nil {
		data.FormerNames = map[int64][]model.OrganizationNameHistory{}
		for _, id := range []int64{c.SenderOrgID, c.OwnerOrgID} {
			data.FormerNames[id] = histories[id]
		}
		for _, rec := range recipients {
			data.FormerNames[rec.OrgID] = histories[rec.OrgID]
		}
	}
	for i := range recipients {
		if recipients[i].OrgID == user.OrgID {
			data.MyRecipient = &recipients[i]
			break
		}
	}
	data.CanManageCase = hasRole(user, model.RoleAdmin, model.RoleStaff) && caseOwnedByOrg(c, nil, user.OrgID)
	data.CanWork = hasRole(user, model.RoleAdmin, model.RoleStaff)
	var recipientStates map[int64]store.RecipientState
	if data.CanWork && c.IsOpenForWork() {
		recipientStates, _ = srv.store.CaseRecipientStates(id)
		data.RecipientStates = map[int64]string{}
		for rid, st := range recipientStates {
			data.RecipientStates[rid] = st.Token()
		}
	}
	if data.CanManageCase {
		// No copy-ready text for a legacy external-outgoing record.
		// buildHandoffTexts also suppresses a current-origin case
		// whenever a migrated external assignee row remains, so no
		// generated text can carry the internal URL outside.
		if c.Kind != model.CaseKindExternalOutgoing {
			handoff := buildHandoffTexts(c, recipients, srv.caseURL(r, c.ID))
			data.Handoff = &handoff
		}
		data.RecipientCandidates = srv.recipientCandidates(c, recipients)
		if c.IsOpenForWork() {
			data.BulkReview, data.BulkComplete, data.BulkRemind = srv.bulkViews(recipients, recipientStates)
		}
	}
	// Assignee and owner candidates (handover_people.go). The
	// consolidating unit may name any internal row's assignee; a
	// recipient unit may name its own row's, so it is offered only
	// its own people. Disabled accounts are never candidates.
	if data.CanWork && (data.CanManageCase || data.MyRecipient != nil) {
		workers, _ := srv.store.ListEnabledWorkers()
		data.AssigneeCandidates = map[int64][]model.User{}
		for _, u := range workers {
			if data.CanManageCase || u.OrgID == user.OrgID {
				data.AssigneeCandidates[u.OrgID] = append(data.AssigneeCandidates[u.OrgID], u)
			}
			if data.CanManageCase && u.OrgID == user.OrgID {
				data.OwnerCandidates = append(data.OwnerCandidates, u)
			}
		}
		// A holder outside the candidate set of their unit — disabled,
		// moved away, or a viewer. Eligibility alone is not enough:
		// an enabled worker of another unit is still the wrong name
		// on this unit's work.
		inUnit := func(userID, orgID int64) bool {
			for _, u := range workers {
				if u.ID == userID && u.OrgID == orgID {
					return true
				}
			}
			return false
		}
		data.OwnerInvalid = data.CanManageCase && c.OwnerUserID > 0 && !inUnit(c.OwnerUserID, user.OrgID)
		data.AssigneeInvalid = map[int64]bool{}
		for _, rec := range recipients {
			if rec.AssignedUserID > 0 && !inUnit(rec.AssignedUserID, rec.OrgID) {
				data.AssigneeInvalid[rec.ID] = true
			}
		}
	}
	if !c.IsForm() {
		all, _ := srv.store.ListSubmissionsForCase(id)
		data.Submissions = visibleSubmissions(c, recipients, all, user)
		data.LatestSubmissions = map[int64]*model.Submission{}
		for rid, subs := range data.Submissions {
			data.LatestSubmissions[rid] = latestSubmission(subs)
		}
	}
	data.NowLocal = time.Now().In(jst).Format("2006-01-02T15:04")
	if c.Kind == model.CaseKindExternalIncoming {
		all, _ := srv.store.ListFinalSubmissions(id)
		data.FinalSubmissions = finalViews(c, all, user)
		if len(all) > 0 {
			data.FinalVersion = all[len(all)-1].Version
		}
	}
	if c.IsForm() {
		all, _ := srv.store.ListFormSubmissionsForCase(id)
		data.FormSubmissions = visibleFormSubmissions(c, recipients, all, user)
	}
	data.CanDuplicate = duplicable(user, c)
	data.Previous, _ = srv.store.PreviousVisible(c, user.OrgID, user.ID)
	data.Next, _ = srv.store.NextVisible(c, user.OrgID, user.ID)
	// The periodic table is the latest year of a monthly report by
	// default; ?editions=all is the whole visible series.
	data.EditionsAll = r.URL.Query().Get("editions") == "all"
	editionLimit := store.EditionHistoryDefault
	if data.EditionsAll {
		editionLimit = 0
	}
	data.Editions, data.EditionsTotal, _ = srv.store.LatestVisibleEditions(c, user.OrgID, user.ID, editionLimit)
	data.CanManagePeriodic = hasRole(user, model.RoleAdmin, model.RoleStaff) && caseOwnedByOrg(c, recipients, user.OrgID)
	if data.CanManagePeriodic && c.PreviousCaseID == 0 {
		data.LinkCandidates, _ = srv.store.LinkCandidates(c, user.OrgID)
	}

	// Editing and deadline management (C-02, D-05). The edit
	// screen belongs to the owning organization in a pre-issuance
	// state; the deadline-change form to the sender organization
	// once the case is issued.
	data.CanEdit = hasRole(user, model.RoleAdmin, model.RoleStaff) &&
		caseOwnedByOrg(c, recipients, user.OrgID) && caseEditableState(c)
	data.CanChangeDeadline = hasRole(user, model.RoleAdmin, model.RoleStaff) &&
		caseOwnedByOrg(c, nil, user.OrgID) && !c.IsTerminal() &&
		!(c.Direction == model.DirectionOutgoing && c.Status == model.CaseDraft)
	deadlineChanges, err := srv.store.ListDeadlineChanges(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "期限変更履歴の取得に失敗しました")
		return
	}
	for i := range deadlineChanges {
		if deadlineChanges[i].Source == model.DeadlineChangeExtensionRequest {
			deadlineChanges[i].Reason = "延長依頼の承認"
		}
	}
	data.DeadlineChanges = deadlineChanges
	extRequests, err := srv.store.ListExtensionRequests(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "延長依頼の取得に失敗しました")
		return
	}
	recipientOrg := map[int64]int64{}
	for _, rec := range recipients {
		recipientOrg[rec.ID] = rec.OrgID
	}
	data.PendingExtension = map[int64]bool{}
	for _, ext := range extRequests {
		if caseOwnedByOrg(c, nil, user.OrgID) || recipientOrg[ext.CaseRecipientID] == user.OrgID {
			if ext.Status == model.ExtensionRequested {
				data.PendingExtension[ext.CaseRecipientID] = true
			}
			data.ExtensionRequests = append(data.ExtensionRequests, ext)
		}
	}
	// Uploads are writes (involved organizations only — the sender
	// organization or a recipient organization, never a watcher-only
	// third organization) with a non-viewer role.
	data.CanUpload = hasRole(user, model.RoleAdmin, model.RoleStaff) && c.Status != model.CaseCancelled &&
		(caseOwnedByOrg(c, nil, user.OrgID) || data.MyRecipient != nil)

	// Attachments (C-05): the live list, with per-row delete
	// permission (uploader, or an administrator).
	attachments, err := srv.store.ListAttachments(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "添付ファイルの取得に失敗しました")
		return
	}
	for _, a := range attachments {
		if a.IsCurrentTemplate() {
			data.CurrentTemplates = append(data.CurrentTemplates, a)
		}
		data.Attachments = append(data.Attachments, attachmentView{
			Attachment: a,
			CanDelete:  hasRole(user, model.RoleAdmin, model.RoleStaff) && (a.UploadedBy == user.ID || hasRole(user, model.RoleAdmin)) && (a.Kind == model.AttachmentReference || caseOwnedByOrg(c, nil, user.OrgID)),
		})
	}
	if data.CanUpload {
		if all, err := srv.store.ListAttachmentsAll(id); err == nil {
			for _, a := range all {
				if !a.DeletedAt.IsZero() && (a.UploadedBy == user.ID || hasRole(user, model.RoleAdmin)) {
					data.DeletedAttachments = append(data.DeletedAttachments, attachmentView{Attachment: a})
				}
			}
		}
	}

	// Watchers （関係者）: listed for everyone who can see the case;
	// the add/remove candidates are loaded only for managers.
	watchers, err := srv.store.ListWatchers(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "関係者の取得に失敗しました")
		return
	}
	data.Watchers = watchers
	data.CanManageWatchers = canManageWatchers(user, c)
	if data.CanManageWatchers {
		candidates, err := srv.store.ListWatcherCandidates(id)
		if err != nil {
			fail(w, http.StatusInternalServerError, "候補者の取得に失敗しました")
			return
		}
		data.WatcherCandidates = candidates
	}

	// Assignment Q&A threads (M-02): load the thread posts the
	// current user may see (sender organization, or the recipient
	// organization of that assignment — never a third organization,
	// not even for watchers) and group them per assignment for the
	// thread sections. The same posts join the activity stream
	// below, labelled with their recipient organization.
	threadPosts, err := srv.store.ListThreadCommentsFor(id, user.OrgID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "質疑スレッドの取得に失敗しました")
		return
	}
	threadByRecipient := map[int64][]model.Comment{}
	for _, cm := range threadPosts {
		threadByRecipient[cm.RecipientID] = append(threadByRecipient[cm.RecipientID], cm)
	}
	for _, rec := range recipients {
		if c.Kind != model.CaseKindExternalOutgoing && (caseOwnedByOrg(c, nil, user.OrgID) || user.OrgID == rec.OrgID) {
			data.Threads = append(data.Threads, threadSection{
				Recipient: rec,
				Comments:  threadByRecipient[rec.ID],
			})
		}
	}

	// Build the activity stream: comments + this case's audit-log
	// entries, merged chronologically (issue-page style).
	comments, err := srv.store.ListComments(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "コメントの取得に失敗しました")
		return
	}
	logs, err := srv.store.ListAuditForCase(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "履歴の取得に失敗しました")
		return
	}
	for _, cm := range comments {
		scope := ""
		if cm.Kind == model.CommentNotice {
			scope = "共通連絡（取りまとめ部署）"
		}
		data.Activity = append(data.Activity, activityItem{
			Time: cm.CreatedAt, Actor: cm.AuthorName, Kind: "comment", Text: commentText(cm),
			Ref: fmt.Sprintf("コメントID %d／案件ID %d", cm.ID, id), Scope: scope,
		})
	}
	for _, cm := range threadPosts {
		data.Activity = append(data.Activity, activityItem{
			Time: cm.CreatedAt, Actor: cm.AuthorName, Kind: "comment", Text: commentText(cm),
			Ref:   fmt.Sprintf("コメントID %d／案件ID %d", cm.ID, id),
			Scope: "質疑：" + cm.RecipientOrgName,
		})
	}
	for _, e := range srv.sanitizeAuditEntries(logs) {
		text := e.Detail
		if text == "" {
			text = e.Action
		}
		actor := e.ActorName
		if actor == "" {
			actor = "システム"
		}
		data.Activity = append(data.Activity, activityItem{
			Time: e.CreatedAt, Actor: actor, Kind: "log", Text: text,
		})
	}
	sort.SliceStable(data.Activity, func(i, j int) bool {
		return data.Activity[i].Time.Before(data.Activity[j].Time)
	})
	data.CanManageRetention = hasRole(user, model.RoleAdmin, model.RoleStaff) && caseOwnedByOrg(c, nil, user.OrgID)
	if c.IsArchived() {
		// Read-only on the page too, not only at the POST gate
		// (retention.go): no form is offered that the server would
		// refuse. Duplicate and the exports stay.
		data.CanManageCase, data.CanWork, data.CanUpload = false, false, false
		data.CanEdit, data.CanChangeDeadline = false, false
		data.CanManagePeriodic, data.CanManageWatchers = false, false
		data.Handoff, data.RecipientCandidates, data.LinkCandidates = nil, nil, nil
		data.DeletedAttachments, data.WatcherCandidates = nil, nil
		data.BulkReview, data.BulkComplete, data.BulkRemind = nil, nil, nil
		for i := range data.Attachments {
			data.Attachments[i].CanDelete = false
		}
	}
	data.StatusOptions = offeredCaseStatuses(c)
	data.NextAction = buildNextAction(data)
	srv.render(w, r, "case_detail.html", c.Title, data)
}

// addComment handles POST /cases/{id}/comments.
func (srv *Server) addComment(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	// Commenting is a write: watcher access alone is not enough —
	// the user's organization must be involved (GetCaseInvolved).
	c, err := srv.store.GetCaseInvolved(id, currentUser(r).OrgID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	body := strings.TrimSpace(r.FormValue("body"))
	if body == "" {
		http.Redirect(w, r, fmt.Sprintf("/cases/%d", id), http.StatusSeeOther)
		return
	}
	user := currentUser(r)
	// The comment row itself is the record; no separate audit entry,
	// so the activity stream does not show a duplicate "commented" log.
	if _, err := srv.store.AddComment(id, user.ID, body); err != nil {
		fail(w, http.StatusInternalServerError, "コメントの保存に失敗しました")
		return
	}
	srv.notifyCaseComment(c, user)
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", id), http.StatusSeeOther)
}

// addAssignmentComment handles POST
// /cases/{id}/recipients/{rid}/comments: one post in the Q&A
// thread of a single recipient assignment (M-02, 疑義照会）.
//
// Visibility/posting rule (M-02): a thread belongs to exactly two
// organizations — the case's sender organization and that
// assignment's recipient organization. Only their users may read
// or post in it. Watchers of the case who belong to a third
// organization cannot post here and never see the thread (see
// store.ListThreadCommentsFor). Like all comments, posts are
// append-only (M-03).
func (srv *Server) addAssignmentComment(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	caseID, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	rid, err := pathID(r, "rid")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な宛先IDです")
		return
	}
	user := currentUser(r)
	// Posting is a write: the user's organization must be involved
	// in the case at all (watcher-only access is not enough).
	c, err := srv.store.GetCaseInvolved(caseID, user.OrgID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	rec, err := srv.store.GetRecipient(rid)
	if err != nil || rec.CaseID != caseID {
		fail(w, http.StatusNotFound, "宛先が見つかりません")
		return
	}
	// …and specifically one of the thread's two organizations.
	// Anything else is the same 404 as a nonexistent assignment, so
	// the thread's existence does not leak.
	if c.Kind == model.CaseKindExternalOutgoing || (!caseOwnedByOrg(c, nil, user.OrgID) && user.OrgID != rec.OrgID) {
		fail(w, http.StatusNotFound, "宛先が見つかりません")
		return
	}
	body := strings.TrimSpace(r.FormValue("body"))
	if body == "" {
		http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
		return
	}
	if _, err := srv.store.AddAssignmentComment(caseID, rid, user.ID, body); err != nil {
		fail(w, http.StatusInternalServerError, "コメントの保存に失敗しました")
		return
	}
	srv.notifyThreadComment(c, rec, user)
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
}

func (srv *Server) updateCaseStatus(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	status := r.FormValue("status")
	// Status changes are writes: watcher access alone is not
	// enough — the user's organization must be involved.
	c, err := srv.store.GetCaseInvolved(id, currentUser(r).OrgID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	// Whitelist per direction so a crafted form cannot set nonsense.
	allowed := map[string]bool{}
	if c.Direction == model.DirectionOutgoing {
		allowed = map[string]bool{model.CaseDraft: true, model.CaseSent: true, model.CaseClosed: true, model.CaseCancelled: true}
	} else {
		allowed = map[string]bool{model.CaseNotStarted: true, model.CaseInProgress: true, model.CaseInReview: true, model.CaseAnswered: true, model.CaseCancelled: true}
	}
	if !caseOwnedByOrg(c, nil, currentUser(r).OrgID) {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	if !allowed[status] {
		fail(w, http.StatusBadRequest, "不正なステータスです")
		return
	}
	// 中止・無効 is terminal and never reopened: a revived inquiry is
	// a new case, so this record stays as it was. Cancelling, closing
	// with rows still unresolved, and reopening a closed / submitted
	// case all need a stated reason — each is a place where the
	// ledger would otherwise assert something nobody can check.
	reason := strings.TrimSpace(r.FormValue("reason"))
	if status == model.CaseCancelled && !confirmChecked(w, r, "再開できない中止・無効にする") {
		return
	}
	var unresolved []string
	if c.Status == model.CaseCancelled {
		msg := "中止・無効の案件は再開できません。必要な場合は複写または次回分として新しい案件を作ってください"
		if c.Kind == model.CaseKindExternalOutgoing {
			msg = "中止・無効の旧記録は再開も複写もできません"
		}
		fail(w, http.StatusBadRequest, msg)
		return
	}
	closing := (c.Direction == model.DirectionOutgoing && status == model.CaseClosed) ||
		(c.Direction == model.DirectionIncoming && status == model.CaseAnswered)
	switch {
	case status == model.CaseCancelled && c.IsTerminal():
		fail(w, http.StatusBadRequest, "既に締切・提出済みの案件は中止・無効にできません")
		return
	case status == model.CaseCancelled && reason == "":
		fail(w, http.StatusBadRequest, "中止・無効には理由が必要です（理由は履歴に残ります）")
		return
	case c.Direction == model.DirectionOutgoing && status == model.CaseDraft && c.Status != model.CaseDraft:
		fail(w, http.StatusBadRequest, "発出した案件は下書きに戻せません（取りやめる場合は中止・無効にしてください）")
		return
	case c.IsTerminal() && status != c.Status && reason == "":
		fail(w, http.StatusBadRequest, "締切・提出済みの案件を再開するには理由が必要です（理由は履歴に残ります）")
		return
	}
	if closing && status != c.Status {
		recipients, err := srv.store.ListRecipients(id)
		if err != nil {
			fail(w, http.StatusInternalServerError, "担当先の取得に失敗しました")
			return
		}
		for _, rec := range recipients {
			if !model.RecipientIsResolved(rec.Status) {
				unresolved = append(unresolved, rec.OrgName+"（"+model.RecipientStatusLabel(rec.Status)+"）")
			}
		}
		if len(unresolved) > 0 && reason == "" {
			fail(w, http.StatusBadRequest, "決着していない担当先（"+strings.Join(unresolved, "、")+"）があるまま締め切るには理由が必要です")
			return
		}
	}
	// Going to 発出済み without a deadline — issuing a draft, or
	// reopening a closed case that never had one — needs the
	// explicit confirmation creation asks for. The status form is
	// a general picker with no place for that checkbox, so the
	// confirmation is its own screen; a reason already stated
	// (reopening needs one) rides through untouched. Nothing has
	// changed when it is shown.
	if status == model.CaseSent && c.Status != model.CaseSent && c.Deadline == "" &&
		r.FormValue("no_deadline_confirm") != "1" {
		msg, button := "この案件には回答期限がありません。発出済みに戻す前に確認してください。何も変更していません。", "期限なしで発出済みに戻す"
		if c.Status == model.CaseDraft {
			msg, button = "この下書きには回答期限がありません。期限を入れる場合はキャンセルして案件を編集してください。何も変更していません。", "期限なしで発出する"
		}
		srv.confirmNoDeadline(w, r, noDeadlineConfirmData{Case: c,
			Action: fmt.Sprintf("/cases/%d/status", id), Status: status, Reason: reason,
			Message: msg, Button: button})
		return
	}
	user := currentUser(r)
	detail := fmt.Sprintf("ステータスを「%s」から「%s」に変更",
		model.CaseStatusLabel(c.Direction, c.Status), model.CaseStatusLabel(c.Direction, status))
	if len(unresolved) > 0 {
		detail += "（未決着：" + strings.Join(unresolved, "、") + "）"
	}
	if reason != "" {
		detail += "（理由：" + reason + "）"
	}
	change := store.CaseStatusChange{CaseID: id, From: c.Status, Status: status, Reason: reason,
		ActorID: user.ID, Issue: c.Direction == model.DirectionOutgoing && status == model.CaseSent, Detail: detail}
	// Issuing an outgoing case stamps its 発出日 (C-02) when none
	// was entered by hand — in the same transaction as the status
	// and its audit row.
	if change.Issue && c.SentDate == "" {
		change.StampSentDate = time.Now().Format("2006-01-02")
	}
	if statusErr := srv.store.ChangeCaseStatusAudited(change); statusErr != nil {
		if statusErr == store.ErrStatusChanged {
			fail(w, http.StatusConflict, "ステータスが変わっています。画面を再読み込みしてください")
			return
		}
		fail(w, http.StatusInternalServerError, "ステータスの更新に失敗しました")
		return
	}
	if status == model.CaseCancelled {
		srv.notifyCaseCancelled(c, reason, user.ID)
	}
	// The draft → sent transition is the 発出 event (N-01): notify
	// each recipient organization's workers.
	if c.Kind == model.CaseKindInternal && status == model.CaseSent && c.Status != model.CaseSent {
		srv.notifyCaseSent(c, user.ID)
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", id), http.StatusSeeOther)
}

// --- Answering ---------------------------------------------------------------

type answerData struct {
	Case      model.Case
	Recipient model.Recipient
	Questions []model.Question
	// QuestionGroups is Questions grouped under their section
	// headings (Q-03), for the form's rendering.
	QuestionGroups []questionGroup
	// Answers holds the form's initial values: the draft value
	// where a draft exists, otherwise the submitted value.
	Answers map[int64]string
	// Submitted holds the formally submitted values (what the
	// sending organization currently sees).
	Submitted map[int64]string
	// Drafts marks the questions that have an unsubmitted draft.
	Drafts map[int64]bool
	// Editable is true while the recipient may still work on its
	// answers （送付済/作成中/差し戻し）. Once the sender's review
	// has started, submitted answers are immutable in principle
	// (Q-07) and the form is read-only.
	Editable bool
	// Errors holds per-question validation messages (Q-05), set
	// only when a submit was rejected and the form is re-rendered
	// with the posted values. FormError is the summary line shown
	// above the form in that case.
	Errors          map[int64]string
	FormError       string
	Previous        *model.Case
	PreviousAnswers map[int64]string
	Proxy           bool
	// Versions are this row's immutable form versions (0022);
	// NowLocal prefills a proxy received date/time.
	Versions []model.FormSubmission
	NowLocal string
	// Posted facts kept on a re-render, so an error in one field
	// does not discard the correction reason or the receipt.
	CorrectionReason string
	ReceivedAt       string
	ReceivedMethod   string
	AnswerToken      string // store.AnswerToken of the state shown
}

// submissionEditable is model.SubmissionEditable: the one window
// rule, shared with bulk reference recording in the store.
func submissionEditable(c model.Case, rec model.Recipient, proxy bool) bool {
	return model.SubmissionEditable(c, rec, proxy)
}

func (srv *Server) loadAnswerContext(w http.ResponseWriter, r *http.Request) (answerData, bool) {
	var data answerData
	caseID, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return data, false
	}
	rid, err := pathID(r, "rid")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な宛先IDです")
		return data, false
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseVisible(caseID, user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return data, false
	}
	rec, err := srv.store.GetRecipient(rid)
	if err != nil || rec.CaseID != caseID {
		fail(w, http.StatusNotFound, "宛先が見つかりません")
		return data, false
	}
	// Answering is done as the recipient organization itself
	// (U-03): the answer screens — read and write alike — are only
	// reachable for the recipient row of the user's own
	// organization. Any other organization's row is a 404, as if it
	// did not exist.
	//
	// The proxy paths are explicit, never inferred from who is
	// looking: an external outgoing case (the counterparty never
	// logs in), ?proxy=1 on a file case, where the consolidating
	// unit registers material sent by mail or storage instead,
	// and ?proxy=1 for an external assignee row preserved on a
	// migrated mixed legacy form case. Internal form input still
	// has no proxy — typing another unit's numbers into a form is
	// the unit's own work — and a unit never proxy-registers itself.
	owner := caseOwnedByOrg(c, nil, user.OrgID)
	proxy := false
	switch {
	case c.Kind == model.CaseKindExternalOutgoing:
		if !owner {
			fail(w, http.StatusNotFound, "宛先が見つかりません")
			return data, false
		}
		proxy = true
	case r.URL.Query().Get("proxy") != "":
		if !owner || rec.OrgID == user.OrgID || (c.IsForm() && rec.OrgKind != model.OrgKindExternal) {
			fail(w, http.StatusNotFound, "宛先が見つかりません")
			return data, false
		}
		proxy = true
	case rec.OrgID != user.OrgID:
		fail(w, http.StatusNotFound, "宛先が見つかりません")
		return data, false
	}
	questions, err := srv.store.ListQuestions(caseID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "調査項目の取得に失敗しました")
		return data, false
	}
	rows, err := srv.store.AnswerRowsByRecipient(rid)
	if err != nil {
		fail(w, http.StatusInternalServerError, "回答の取得に失敗しました")
		return data, false
	}
	// This context is only ever built for the recipient's own
	// organization (checked above), so exposing draft values here
	// stays within Q-06 / U-03.
	data = answerData{
		Case:           c,
		Recipient:      rec,
		Questions:      questions,
		QuestionGroups: groupQuestions(questions),
		Answers:        map[int64]string{},
		Submitted:      map[int64]string{},
		Drafts:         map[int64]bool{},
		Editable:       submissionEditable(c, rec, proxy), Proxy: proxy,
	}
	data.Previous, data.PreviousAnswers, _ = srv.store.PreviousSubmittedAnswersFor(c, user.OrgID, rec.OrgID, user.ID)
	if c.IsForm() {
		data.Versions, _ = srv.store.ListFormSubmissionsForRecipient(rid)
		data.AnswerToken, _ = srv.store.AnswerToken(rid)
	}
	data.NowLocal = time.Now().In(jst).Format("2006-01-02T15:04")
	for _, a := range rows {
		data.Submitted[a.QuestionID] = a.Value
		data.Answers[a.QuestionID] = a.Value
		if a.HasDraft {
			data.Drafts[a.QuestionID] = true
			data.Answers[a.QuestionID] = a.DraftValue
		}
	}
	return data, true
}

func (srv *Server) answerForm(w http.ResponseWriter, r *http.Request) {
	data, ok := srv.loadAnswerContext(w, r)
	if !ok {
		return
	}
	if !data.Case.IsForm() {
		receipt, _ := strconv.Atoi(r.URL.Query().Get("receipt"))
		srv.render(w, r, "submission.html", "提出を記録", srv.buildSubmissionData(data, currentUser(r), receipt))
		return
	}
	srv.render(w, r, "answer.html", "回答入力", data)
}

// submitAnswer handles both POST actions of the answer form,
// selected by the form's "action" field:
//
//	action=draft  下書き保存: values are stored as drafts, visible
//	              only to the answering organization (Q-06). The
//	              recipient status becomes 作成中 and any previously
//	              submitted values stay in force for everyone else.
//	action=submit 提出 (the default, for compatibility): the values
//	              are validated first (Q-05, see validate.go). On a
//	              validation failure nothing is stored, the status
//	              does not change, and the form is re-rendered with
//	              the posted values and per-question errors. On
//	              success the values become the submitted answers
//	              and the recipient status becomes 回答済.
func (srv *Server) submitAnswer(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	data, ok := srv.loadAnswerContext(w, r)
	if !ok {
		return
	}
	if !data.Editable {
		fail(w, http.StatusForbidden, "この宛先の回答は現在のステータスでは編集できません")
		return
	}
	if !data.Case.IsForm() {
		srv.submitFiles(w, r, data)
		return
	}
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	values := map[int64]string{}
	for _, q := range data.Questions {
		name := fmt.Sprintf("q_%d", q.ID)
		switch q.Type {
		case model.QuestionSelectMulti:
			// Checkboxes post one value per chosen option; the
			// stored answer joins them with newlines.
			var chosen []string
			seen := map[string]bool{}
			for _, v := range r.Form[name] {
				if v = strings.TrimSpace(v); v != "" && !seen[v] {
					seen[v] = true
					chosen = append(chosen, v)
				}
			}
			values[q.ID] = strings.Join(chosen, "\n")
		case model.QuestionAmount:
			// Commas are accepted on input and normalized away
			// on save (drafts and submissions alike), so stored
			// amounts are always plain integers.
			values[q.ID] = normalizeAmountValue(strings.TrimSpace(r.FormValue(name)))
		default:
			values[q.ID] = strings.TrimSpace(r.FormValue(name))
		}
	}
	user := currentUser(r)
	data.CorrectionReason = r.FormValue("correction_reason")
	data.ReceivedAt = r.FormValue("received_at")
	data.ReceivedMethod = r.FormValue("received_method")
	// again re-renders this form with every posted value, at the
	// status the plain error used to carry.
	again := func(status int, msg string) {
		data.Answers = values
		data.FormError = msg
		srv.renderStatus(w, r, status, "answer.html", "回答入力", data)
	}
	// The token of the state the screen showed, not the one just
	// re-read: a validation error keeps it, and only a conflict —
	// after saying so — re-bases the kept values on the new state.
	postedToken := r.FormValue("answer_token")
	data.AnswerToken = postedToken
	conflict := func() {
		data.AnswerToken, _ = srv.store.AnswerToken(data.Recipient.ID)
		again(http.StatusConflict, "この画面を開いたあとに、下書き・提出・ステータスのどれかが変わっています。何も保存していません。入力した内容はこの画面に残してあります。別のタブで現在を確認し、必要な部分だけ直してから、もう一度保存してください")
	}
	if postedToken == "" {
		conflict()
		return
	}

	if r.FormValue("action") == "draft" {
		audit := store.AuditRecord{ActorID: user.ID, Action: "recipient.answer_draft",
			EntityType: "case", EntityID: data.Case.ID, Detail: answerAuditText(data, "下書き保存")}
		if err := srv.store.SaveDraftAnswersGuarded(data.Recipient.ID, values, postedToken, data.Proxy, &audit); err != nil {
			if errors.Is(err, store.ErrStaleState) || errors.Is(err, store.ErrRecipientNotEditable) || errors.Is(err, store.ErrCaseArchived) {
				conflict()
				return
			}
			fail(w, http.StatusInternalServerError, "下書きの保存に失敗しました")
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/cases/%d", data.Case.ID), http.StatusSeeOther)
		return
	}

	// Q-05: submission is validated server-side (draft saves are
	// not — see validate.go). A rejected submit persists nothing:
	// the form is re-rendered with the posted values kept in the
	// fields and an error per offending question, so no input is
	// lost and the recipient status stays as it was.
	if errs := validateAnswers(data.Questions, values); len(errs) > 0 {
		data.Answers = values
		data.Errors = errs
		again(http.StatusUnprocessableEntity, "入力内容に誤りがあります。赤字の項目を修正して、もう一度提出してください。（この内容を残したい場合は「下書き保存」を押してください）")
		return
	}

	meta := store.FormSubmissionMeta{ActorID: user.ID, Proxy: data.Proxy, ExpectedToken: postedToken,
		CorrectionReason: strings.TrimSpace(r.FormValue("correction_reason"))}
	if data.Proxy {
		receivedAt, err := parseReceivedAt(r.FormValue("received_at"))
		if err != nil || receivedAt.After(time.Now().Add(5*time.Minute)) {
			again(http.StatusBadRequest, "代理入力には、実際に受け取った日時（未来でないもの）が必要です")
			return
		}
		meta.ReceivedAt, meta.ReceivedMethod = receivedAt, r.FormValue("received_method")
		if !model.ValidReceivedMethod(meta.ReceivedMethod) {
			again(http.StatusBadRequest, "代理入力には、受け取った手段（メール・共有フォルダ・紙など）が必要です")
			return
		}
	}
	_, err := srv.store.SubmitFormAnswersAudited(data.Recipient.ID, values, meta, func(v model.FormSubmission) store.AuditRecord {
		return store.AuditRecord{ActorID: user.ID, Action: "recipient.answer", EntityType: "case", EntityID: data.Case.ID,
			Detail: answerAuditText(data, fmt.Sprintf("提出（第%d版）", v.Version))}
	})
	if errors.Is(err, store.ErrStaleState) || errors.Is(err, store.ErrRecipientNotEditable) || errors.Is(err, store.ErrCaseArchived) {
		conflict()
		return
	}
	if errors.Is(err, store.ErrCorrectionReasonRequired) {
		again(http.StatusBadRequest, "2回目以降の提出には訂正理由が必要です（何を、なぜ直したか。版と一緒に残ります）")
		return
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "回答の保存に失敗しました")
		return
	}
	// Recipient status, incoming-case move and audit committed with the version.
	if !data.Proxy {
		srv.notifyAnswerSubmitted(data.Case, data.Recipient, user.ID)
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", data.Case.ID), http.StatusSeeOther)
}

// --- Aggregation ---------------------------------------------------------------

type aggregateData struct {
	Case       model.Case
	Questions  []model.Question
	Recipients []model.Recipient
	// QuestionGroups is Questions grouped under their section
	// headings (Q-03), for the per-question summary cards.
	QuestionGroups []questionGroup
	// Values[recipientID][questionID] = answer value
	Values map[int64]map[int64]string
	// SelectCounts[questionID][option] = count, for select and
	// select_multi questions. A multi-select answer counts once
	// under each option it chose.
	SelectCounts map[int64]map[string]int
	// NumericSums / NumericCounts aggregate the number and amount
	// questions: the sum of the submitted values and how many
	// answers went into it. Amount values are stored normalized
	// (plain integers), so they sum like numbers.
	NumericSums   map[int64]float64
	NumericCounts map[int64]int
	// AnswerCounts[questionID] = number of non-empty submitted
	// answers, for every question type.
	AnswerCounts      map[int64]int
	Previous          *model.Case
	PrevMatched       map[int64]bool
	PrevSelectCounts  map[int64]map[string]int
	PrevNumericSums   map[int64]float64
	PrevNumericCounts map[int64]int
	Submissions       map[int64][]model.Submission
	LatestSubmissions map[int64]*model.Submission
	CanDownloadZIP    bool
	// Scope is "done" (default) or "all"; counts say exactly who
	// is in the totals and who is not (0022).
	Scope            string
	Included         map[int64]bool
	IncludedCount    int
	SubmittedCount   int // answered+reviewing+done
	ReturnedCount    int
	ExceptionCount   int
	UnsubmittedCount int
}

func (srv *Server) aggregate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseVisible(id, user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	questions, err := srv.store.ListQuestions(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "調査項目の取得に失敗しました")
		return
	}
	recipients, err := srv.store.ListRecipients(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "宛先の取得に失敗しました")
		return
	}
	answers, err := srv.store.CaseAnswers(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "回答の取得に失敗しました")
		return
	}
	scope := aggregateDone
	if r.URL.Query().Get("scope") == aggregateAll {
		scope = aggregateAll
	}
	included := map[int64]bool{}
	for _, rcp := range recipients {
		included[rcp.ID] = aggregationIncluded(scope, rcp.Status)
	}
	var counted []model.Answer
	for _, a := range answers {
		if included[a.CaseRecipientID] {
			counted = append(counted, a)
		}
	}
	data := aggregateData{
		Case:           c,
		Questions:      questions,
		Recipients:     recipients,
		QuestionGroups: groupQuestions(questions),
		Values:         map[int64]map[int64]string{},
		SelectCounts:   map[int64]map[string]int{},
		NumericSums:    map[int64]float64{},
		NumericCounts:  map[int64]int{},
		AnswerCounts:   map[int64]int{},
		Scope:          scope, Included: included,
	}
	for _, rcp := range recipients {
		if included[rcp.ID] {
			data.IncludedCount++
		}
		switch {
		case aggregationIncluded(aggregateAll, rcp.Status):
			data.SubmittedCount++
		case rcp.Status == model.RecipientReturned:
			data.ReturnedCount++
		case model.RecipientIsException(rcp.Status):
			data.ExceptionCount++
		default:
			data.UnsubmittedCount++
		}
	}
	for _, a := range counted {
		if a.Value != "" {
			data.AnswerCounts[a.QuestionID]++
		}
	}
	for _, rcp := range recipients {
		data.Values[rcp.ID] = map[int64]string{}
	}
	for _, a := range answers {
		if _, ok := data.Values[a.CaseRecipientID]; !ok {
			data.Values[a.CaseRecipientID] = map[int64]string{}
		}
		data.Values[a.CaseRecipientID][a.QuestionID] = a.Value
	}
	for _, q := range questions {
		switch q.Type {
		case model.QuestionSelect:
			counts := map[string]int{}
			for _, a := range counted {
				if a.QuestionID == q.ID && a.Value != "" {
					counts[a.Value]++
				}
			}
			data.SelectCounts[q.ID] = counts
		case model.QuestionSelectMulti:
			counts := map[string]int{}
			for _, a := range counted {
				if a.QuestionID != q.ID {
					continue
				}
				for _, tok := range splitMultiValue(a.Value) {
					counts[tok]++
				}
			}
			data.SelectCounts[q.ID] = counts
		case model.QuestionNumber, model.QuestionAmount:
			var sum float64
			var n int
			for _, a := range counted {
				if a.QuestionID != q.ID || a.Value == "" {
					continue
				}
				if f, err := strconv.ParseFloat(a.Value, 64); err == nil {
					sum += f
					n++
				}
			}
			data.NumericSums[q.ID] = sum
			data.NumericCounts[q.ID] = n
		}
	}
	if !c.IsForm() {
		all, _ := srv.store.ListSubmissionsForCase(id)
		data.Submissions = visibleSubmissions(c, recipients, all, user)
		data.LatestSubmissions = map[int64]*model.Submission{}
		for rid, subs := range data.Submissions {
			data.LatestSubmissions[rid] = latestSubmission(subs)
		}
		data.CanDownloadZIP = caseOwnedByOrg(c, nil, user.OrgID)
	}
	data.PrevMatched = map[int64]bool{}
	data.PrevSelectCounts = map[int64]map[string]int{}
	data.PrevNumericSums = map[int64]float64{}
	data.PrevNumericCounts = map[int64]int{}
	if prev, _ := srv.store.PreviousVisible(c, user.OrgID, user.ID); prev != nil {
		data.Previous = prev
		prevQ, _ := srv.store.ListQuestions(prev.ID)
		prevAll, _ := srv.store.CaseAnswers(prev.ID) // submitted only
		prevRecs, _ := srv.store.ListRecipients(prev.ID)
		// The previous edition is read in the same scope, or the
		// comparison would mix confirmed and unchecked totals.
		prevIncluded := map[int64]bool{}
		for _, rcp := range prevRecs {
			prevIncluded[rcp.ID] = aggregationIncluded(scope, rcp.Status)
		}
		var prevA []model.Answer
		for _, a := range prevAll {
			if prevIncluded[a.CaseRecipientID] {
				prevA = append(prevA, a)
			}
		}
		matches := store.MatchQuestions(questions, prevQ)
		for _, q := range questions {
			pq, ok := matches[q.ID]
			if !ok {
				continue
			}
			data.PrevMatched[q.ID] = true
			counts := map[string]int{}
			for _, a := range prevA {
				if a.QuestionID != pq.ID || a.Value == "" {
					continue
				}
				switch q.Type {
				case model.QuestionSelect:
					counts[a.Value]++
				case model.QuestionSelectMulti:
					for _, t := range splitMultiValue(a.Value) {
						counts[t]++
					}
				case model.QuestionNumber, model.QuestionAmount:
					if f, e := strconv.ParseFloat(a.Value, 64); e == nil {
						data.PrevNumericSums[q.ID] += f
						data.PrevNumericCounts[q.ID]++
					}
				}
			}
			data.PrevSelectCounts[q.ID] = counts
		}
	}
	title := "集計：" + c.Title
	if !c.IsForm() {
		title = "提出物一覧：" + c.Title
	}
	srv.render(w, r, "aggregate.html", title, data)
}

// The audit log lives in records.go (0022: filters, pagination, CSV).

func makeNewCaseData(orgs []model.Organization, users []model.User, user model.User, kind, errMsg string) newCaseData {
	// Only the two origins are creatable; a legacy kind never
	// reaches here (the handlers refuse it), and anything else
	// falls back to internal-origin.
	if kind != model.CaseKindExternalIncoming {
		kind = model.CaseKindInternal
	}
	d := newCaseData{Organizations: orgs, OrgUsers: orgUsersOf(users, user.OrgID), Kind: kind, CurrentOrgID: user.OrgID, Error: errMsg}
	d.CreationToken, _ = store.RandomToken()
	for _, o := range orgs {
		if !o.Active {
			continue
		}
		if o.Kind == model.OrgKindExternal {
			d.ExternalOrgs = append(d.ExternalOrgs, o)
		} else {
			d.InternalUnits = append(d.InternalUnits, o)
		}
	}
	switch kind {
	case model.CaseKindExternalIncoming:
		d.RecipientLabel = "担当部署（複数選択可）"
		d.RecipientOptions = d.InternalUnits
	default:
		d.RecipientLabel = "担当部署（組織内部署・複数選択可）"
		for _, o := range d.InternalUnits {
			if o.ID != user.OrgID {
				d.RecipientOptions = append(d.RecipientOptions, o)
			}
		}
	}
	return d
}

func answerAuditText(data answerData, action string) string {
	if data.Proxy {
		return fmt.Sprintf("担当者が外部組織「%s」から受け取った回答を代理入力（%s）", data.Recipient.OrgName, action)
	}
	return fmt.Sprintf("%s が回答を%s", data.Recipient.OrgName, action)
}

// assignRecipient handles POST /cases/{id}/recipients/{rid}/assign:
// set or clear one internal recipient row's assignee. Two units may
// do it — the consolidating unit, and the recipient unit itself for
// its own row, because who answers inside a unit is that unit's
// decision and its April transfers are invisible to the sender.
// Anyone else, watchers included, gets a 404. External rows have no
// assignee: nobody there logs in. The assignee must be an enabled
// worker of the recipient unit. The change is audit-logged against
// the case (its activity stream) and the new assignee is notified.
func (srv *Server) assignRecipient(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	caseID, _ := pathID(r, "id")
	rid, _ := pathID(r, "rid")
	user := currentUser(r)
	c, err := srv.store.GetCaseInvolved(caseID, user.OrgID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	rec, err := srv.store.GetRecipient(rid)
	if err != nil || rec.CaseID != caseID || rec.OrgKind != model.OrgKindInternal ||
		(!caseOwnedByOrg(c, nil, user.OrgID) && rec.OrgID != user.OrgID) {
		fail(w, http.StatusNotFound, "宛先が見つかりません")
		return
	}
	_ = r.ParseForm()
	raw := r.FormValue("assigned_user_id")
	if raw == "current" {
		// Placeholder for a current assignee who is no longer an
		// eligible candidate; submitting it changes nothing.
		http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
		return
	}
	uid, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || uid < 0 {
		fail(w, http.StatusBadRequest, "担当部署の担当者を選んでください")
		return
	}
	if uid == rec.AssignedUserID {
		http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
		return
	}
	name := "未指定"
	if uid > 0 {
		u, err := srv.store.EligibleWorker(uid, rec.OrgID)
		if errors.Is(err, store.ErrInvalidPerson) {
			fail(w, http.StatusBadRequest, "担当者は、担当部署の有効な利用者から選んでください")
			return
		}
		if err != nil {
			fail(w, http.StatusInternalServerError, "利用者の確認に失敗しました")
			return
		}
		name = u.Name
	}
	if err := srv.store.AssignRecipientUser(rid, uid); err != nil {
		fail(w, http.StatusInternalServerError, "担当者の保存に失敗しました")
		return
	}
	oldName := rec.AssignedUserName
	if oldName == "" {
		oldName = "未指定"
	}
	_ = srv.store.Audit(user.ID, "recipient.assign", "case", caseID,
		fmt.Sprintf("%s の担当者を変更：%s→%s", rec.OrgName, oldName, name))
	if uid > 0 {
		srv.notifyUsers([]int64{uid}, caseID, notifyAssignmentChanged,
			fmt.Sprintf("照会「%s」の%sの担当者があなたに変更されました", c.Title, rec.OrgName), user.ID)
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
}
