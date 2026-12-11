package web

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"shokai/internal/model"
	"shokai/internal/store"
)

// Case editing (C-01/C-02), deadline changes and extension
// requests (D-05) — handlers for:
//
//	GET  /cases/{id}/edit                              edit screen
//	POST /cases/{id}/edit                              save edits
//	POST /cases/{id}/deadline                          deadline change (reason required)
//	POST /cases/{id}/recipients/{rid}/extension        file an extension request
//	POST /cases/{id}/extensions/{eid}/decision         approve / reject a request
//
// Edit-state rules (also documented in store/case_edit.go):
//   * The edit screen belongs to the organization that owns the
//     case's content: the sender organization for outgoing cases,
//     the (registering) recipient organization for incoming ones.
//     Any other organization gets the same 404 as for an invisible
//     case; watchers never edit.
//   * The full edit screen (title, summary, 根拠， 文書番号， 発出日，
//     担当者, 承認者, questions, recipients) is open only in the
//     pre-issuance states: outgoing 下書き， incoming 未着手/作成中.
//     After 発出， questions and recipients are locked — the
//     requirements (3.1) say issued questions are not changed in
//     principle — and the screen refuses with that explanation.
//   * The deadline is the one field that stays changeable after
//     issuance, but only through the dedicated deadline action and
//     always with a reason: every change is recorded in the
//     deadline history (D-05). The same rule applies inside the
//     edit screen: a changed deadline requires the reason field.
//   * Extension requests （延長依頼） are filed by a recipient
//     organization against its own assignment and decided by the
//     sender organization (requested -> approved/rejected).
//     Approving moves the case deadline (deadlines are case-level
//     in this schema) through the same history mechanism.

// caseOwnedByOrg reports whether orgID is the side that owns the
// case's content: the sender organization for outgoing cases, a
// recipient organization for incoming ones.
func caseOwnedByOrg(c model.Case, recipients []model.Recipient, orgID int64) bool {
	return c.OwnedByOrg(orgID)
}

// caseEditableState reports whether the case is in a state where
// the full edit screen is open （発出前）.
func caseEditableState(c model.Case) bool {
	if c.Direction == model.DirectionOutgoing {
		return c.Status == model.CaseDraft
	}
	return c.Status == model.CaseNotStarted || c.Status == model.CaseInProgress
}

// loadEditableCase resolves the case for the edit screen: the user
// must have a content role, their organization must be involved
// (watcher access is not enough) and must be the owning side.
func (srv *Server) loadEditableCase(w http.ResponseWriter, r *http.Request) (model.Case, []model.Recipient, bool) {
	var none model.Case
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return none, nil, false
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseInvolved(id, user.OrgID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return none, nil, false
	}
	recipients, err := srv.store.ListRecipients(id)
	if err != nil {
		fail(w, http.StatusInternalServerError, "宛先の取得に失敗しました")
		return none, nil, false
	}
	if !caseOwnedByOrg(c, recipients, user.OrgID) {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return none, nil, false
	}
	return c, recipients, true
}

// --- Edit screen ---------------------------------------------------------

type editQuestionRow struct {
	Index    int
	ID       int64 // 0 = blank spare row (a new question when filled in)
	Label    string
	Type     string
	Options  string
	Required bool
	// Q-02/Q-03 definition settings (migration 0011).
	Section       string
	HelpText      string
	Example       string
	Unit          string
	DecimalPlaces int    // -1 = unconstrained (blank in the form)
	DecimalsText  string // posted text on a re-render, valid or not
	MinValue      string
	MaxValue      string
}

type editCaseData struct {
	Case            model.Case
	Rows            []editQuestionRow
	RecipientOrgIDs map[int64]bool
	Organizations   []model.Organization
	OrgUsers        []model.User
	Error           string
	DeadlineReason  string
	EditToken       string // store.CaseEditToken of the state shown
}

func (srv *Server) buildEditCaseData(c model.Case, recipients []model.Recipient, errMsg string) (editCaseData, error) {
	questions, err := srv.store.ListQuestions(c.ID)
	if err != nil {
		return editCaseData{}, err
	}
	token, err := srv.store.CaseEditToken(c.ID)
	if err != nil {
		return editCaseData{}, err
	}
	orgs, err := srv.store.ListOrganizations()
	if err != nil {
		return editCaseData{}, err
	}
	// OrgUsers is filled in by the caller (it is the editor's own
	// organization's users, for the 担当者・承認者 selects).
	data := editCaseData{
		Case:            c,
		RecipientOrgIDs: map[int64]bool{},
		Organizations:   orgs,
		Error:           errMsg,
		EditToken:       token,
	}
	for _, rec := range recipients {
		data.RecipientOrgIDs[rec.OrgID] = true
	}
	// The candidates must be exactly what ValidateCaseParties
	// accepts for the kind, or the screen cannot be saved at all:
	//   internal          — internal units, the sender excluded;
	//   external_incoming — internal units, the consolidating unit
	//                       included (it usually has its own share
	//                       to answer; the sender is external, so
	//                       it never appears here);
	//   external_outgoing (legacy record only) — external
	//                       organizations, so an existing draft can
	//                       still be edited and finished. The kind
	//                       itself is never editable: the handler
	//                       always validates against c.Kind, so no
	//                       case converts to or from the legacy
	//                       shape.
	// Incoming used to offer external organizations while
	// validation demanded internal units, which made departments
	// unaddable and the title and internal deadline uneditable.
	// An inactive unit already on the case stays listed (and
	// checked), so a reorganization does not silently drop it.
	want := model.OrgKindInternal
	if c.Kind == model.CaseKindExternalOutgoing {
		want = model.OrgKindExternal
	}
	data.Organizations = nil
	for _, o := range orgs {
		if o.Kind == want && (o.Active || data.RecipientOrgIDs[o.ID]) && (c.Kind == model.CaseKindExternalIncoming || o.ID != c.SenderOrgID) {
			data.Organizations = append(data.Organizations, o)
		}
	}
	// Existing questions plus five blank rows for additions.
	for i, q := range questions {
		data.Rows = append(data.Rows, editQuestionRow{
			Index: i + 1, ID: q.ID, Label: q.Label, Type: q.Type, Options: q.Options, Required: q.Required,
			Section: q.Section, HelpText: q.HelpText, Example: q.Example, Unit: q.Unit,
			DecimalPlaces: q.DecimalPlaces, MinValue: q.MinValue, MaxValue: q.MaxValue,
		})
	}
	for i := 0; i < 5; i++ {
		data.Rows = append(data.Rows, editQuestionRow{Index: len(data.Rows) + 1, Type: model.QuestionText, DecimalPlaces: -1})
	}
	return data, nil
}

// orgUsersOf filters a user list down to one organization.
func orgUsersOf(users []model.User, orgID int64) []model.User {
	var out []model.User
	for _, u := range users {
		if u.OrgID == orgID {
			out = append(out, u)
		}
	}
	return out
}

func (srv *Server) editCaseForm(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	c, recipients, ok := srv.loadEditableCase(w, r)
	if !ok {
		return
	}
	if !caseEditableState(c) {
		fail(w, http.StatusBadRequest, "この案件は発出済みのため編集できません。調査項目・宛先は発出後に変更しない原則です（期限の変更は案件詳細の「期限変更」から理由付きで行えます）")
		return
	}
	data, err := srv.buildEditCaseData(c, recipients, "")
	if err != nil {
		fail(w, http.StatusInternalServerError, "編集画面の取得に失敗しました")
		return
	}
	// 担当者・承認者 selects list the editor's own organization.
	users, _ := srv.store.ListUsers()
	data.OrgUsers = orgUsersOf(users, currentUser(r).OrgID)
	srv.render(w, r, "case_edit.html", "案件を編集", data)
}

// editAgain re-renders the edit screen with the posted values in
// place of the stored ones, so a validation error discards nothing.
func (srv *Server) editAgain(w http.ResponseWriter, r *http.Request, c model.Case, recipients []model.Recipient, user model.User, status int, msg string) {
	data, err := srv.buildEditCaseData(c, recipients, msg)
	if err != nil {
		fail(w, http.StatusInternalServerError, "編集画面の取得に失敗しました")
		return
	}
	users, _ := srv.store.ListUsers()
	data.OrgUsers = orgUsersOf(users, user.OrgID)
	data.DeadlineReason = r.FormValue("deadline_reason")
	if _, ok := r.Form["edit_token"]; ok {
		// Keep the token the screen was shown with: a validation
		// error must not quietly re-base a stale screen onto
		// somebody else's edit. The conflict path sets a fresh
		// token explicitly, after telling the person.
		data.EditToken = r.FormValue("edit_token")
	}
	v := &data.Case
	v.Title, v.Description = r.FormValue("title"), r.FormValue("description")
	v.Basis, v.DocNumber, v.SentDate = r.FormValue("basis"), r.FormValue("doc_number"), r.FormValue("sent_date")
	v.Deadline, v.DeadlineTime = r.FormValue("deadline"), r.FormValue("deadline_time")
	if _, ok := r.Form["internal_deadline"]; ok {
		v.InternalDeadline, v.InternalDeadlineTime = r.FormValue("internal_deadline"), r.FormValue("internal_deadline_time")
	}
	if m := r.FormValue("response_method"); m == model.ResponseFile || m == model.ResponseForm {
		v.ResponseMethod = m
	}
	if h := r.FormValue("file_handoff"); model.ValidFileHandoff(h) {
		v.FileHandoff = h
	}
	if cad := r.FormValue("cadence"); model.ValidCadence(cad) {
		v.Cadence = cad
	}
	v.OwnerUserID, _ = strconv.ParseInt(r.FormValue("owner_user_id"), 10, 64)
	v.ApproverUserID, _ = strconv.ParseInt(r.FormValue("approver_user_id"), 10, 64)
	data.RecipientOrgIDs = map[int64]bool{}
	for _, raw := range r.Form["recipient_org_id"] {
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil {
			data.RecipientOrgIDs[id] = true
		}
	}
	var rows []editQuestionRow
	for i := 1; ; i++ {
		if _, ok := r.Form[fmt.Sprintf("q%d_label", i)]; !ok {
			break
		}
		q, _ := parseQuestionFields(r, fmt.Sprintf("q%d", i))
		id, _ := strconv.ParseInt(r.FormValue(fmt.Sprintf("q%d_id", i)), 10, 64)
		rows = append(rows, editQuestionRow{Index: i, ID: id, Label: q.Label, Type: q.Type,
			Options: q.Options, Required: q.Required, Section: q.Section, HelpText: q.HelpText,
			Example: q.Example, Unit: q.Unit, DecimalPlaces: q.DecimalPlaces,
			DecimalsText: r.FormValue(fmt.Sprintf("q%d_decimals", i)), MinValue: q.MinValue, MaxValue: q.MaxValue})
	}
	if len(rows) > 0 {
		data.Rows = rows
	}
	srv.renderStatus(w, r, status, "case_edit.html", "案件を編集", data)
}

func (srv *Server) updateCase(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	c, recipients, ok := srv.loadEditableCase(w, r)
	if !ok {
		return
	}
	if !caseEditableState(c) {
		fail(w, http.StatusBadRequest, "この案件は発出済みのため編集できません。調査項目・宛先は発出後に変更しない原則です（期限の変更は案件詳細の「期限変更」から理由付きで行えます）")
		return
	}
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	user := currentUser(r)

	// --- validate everything before mutating --------------------
	title := strings.TrimSpace(r.FormValue("title"))
	if title == "" {
		srv.editAgain(w, r, c, recipients, user, 0, "件名は必須です")
		return
	}
	newDeadline := r.FormValue("deadline")
	newDeadlineTime := r.FormValue("deadline_time")
	if _, present := r.Form["deadline_time"]; !present {
		newDeadlineTime = c.DeadlineTime
	}
	if newDeadline == "" {
		newDeadlineTime = ""
	}
	if !model.ValidDate(newDeadline) || !model.ValidClock(newDeadlineTime) ||
		!model.ValidDate(r.FormValue("internal_deadline")) || !model.ValidClock(r.FormValue("internal_deadline_time")) {
		srv.editAgain(w, r, c, recipients, user, http.StatusBadRequest, "期限の日付・時刻が不正です")
		return
	}
	deadlineReason := strings.TrimSpace(r.FormValue("deadline_reason"))
	deadlineChanged := newDeadline != c.Deadline || newDeadlineTime != c.DeadlineTime
	if deadlineChanged && deadlineReason == "" {
		srv.editAgain(w, r, c, recipients, user, 0, "回答期限を変更する場合は、変更理由を入力してください（理由は変更履歴に残ります）")
		return
	}

	// Questions: rows q1..qN as rendered, each carrying its
	// question ID. A filled row updates (or inserts) a question; a
	// blanked existing row deletes that question; blank spare rows
	// are ignored.
	var edits []store.QuestionEdit
	for i := 1; ; i++ {
		labelKey := fmt.Sprintf("q%d_label", i)
		if _, present := r.Form[labelKey]; !present {
			break
		}
		qid, _ := strconv.ParseInt(r.FormValue(fmt.Sprintf("q%d_id", i)), 10, 64)
		if strings.TrimSpace(r.FormValue(labelKey)) == "" {
			continue
		}
		q, defErr := parseQuestionFields(r, fmt.Sprintf("q%d", i))
		if defErr != "" {
			srv.editAgain(w, r, c, recipients, user, 0, fmt.Sprintf("調査項目%d：%s", i, defErr))
			return
		}
		edits = append(edits, store.QuestionEdit{ID: qid, Question: q})
	}

	responseMethod := r.FormValue("response_method")
	if responseMethod == "" {
		responseMethod = c.ResponseMethod
	}
	if responseMethod != model.ResponseFile && responseMethod != model.ResponseForm {
		srv.editAgain(w, r, c, recipients, user, http.StatusBadRequest, "不正な回答方法です")
		return
	}
	if responseMethod != c.ResponseMethod {
		has, err := srv.store.CaseHasResponses(c.ID)
		if err != nil || has {
			srv.editAgain(w, r, c, recipients, user, http.StatusBadRequest, "回答・提出が始まった案件の回答方法は変更できません")
			return
		}
	}
	if responseMethod == model.ResponseFile {
		edits = nil
	} else if len(edits) == 0 {
		srv.editAgain(w, r, c, recipients, user, http.StatusBadRequest, "画面入力の場合は調査項目を1つ以上入力してください")
		return
	}

	// Recipients of every kind: an incoming case's responsible
	// departments change here too. ValidateCaseParties enforces the
	// kind's shape; existing carries the rows already on the case
	// (sender and consolidating unit included) so inactive ones
	// survive an edit that keeps them.
	var recipientOrgs []int64
	for _, v := range r.Form["recipient_org_id"] {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil && id > 0 {
			recipientOrgs = append(recipientOrgs, id)
		}
	}
	existing := map[int64]bool{c.SenderOrgID: true, c.OwnerOrgID: true}
	for _, rec := range recipients {
		existing[rec.OrgID] = true
	}
	if err := srv.store.ValidateCaseParties(c.Kind, c.SenderOrgID, c.OwnerOrgID, recipientOrgs, existing); err != nil {
		srv.editAgain(w, r, c, recipients, user, http.StatusBadRequest, "案件種類に対して担当部署・宛先の組み合わせが正しくありません")
		return
	}

	ownerID := parseOrgUserID(srv, r.FormValue("owner_user_id"), user.OrgID, c.OwnerUserID)
	approverID := parseOrgUserID(srv, r.FormValue("approver_user_id"), user.OrgID, c.ApproverUserID)

	internalDeadline, internalDeadlineTime := r.FormValue("internal_deadline"), r.FormValue("internal_deadline_time")
	if _, present := r.Form["internal_deadline"]; !present {
		internalDeadline, internalDeadlineTime = c.InternalDeadline, c.InternalDeadlineTime
	} else if _, present := r.Form["internal_deadline_time"]; !present && internalDeadline == c.InternalDeadline {
		internalDeadlineTime = c.InternalDeadlineTime
	}
	fileHandoff := r.FormValue("file_handoff")
	if fileHandoff == "" && r.FormValue("links_allowed") == "0" {
		fileHandoff = model.FileHandoffUpload
	}
	if fileHandoff != "" && !model.ValidFileHandoff(fileHandoff) {
		srv.editAgain(w, r, c, recipients, user, http.StatusBadRequest, "ファイルの受け渡し方針が不正です")
		return
	}
	basics := store.CaseBasics{
		Title:          title,
		Description:    strings.TrimSpace(r.FormValue("description")),
		Basis:          strings.TrimSpace(r.FormValue("basis")),
		DocNumber:      strings.TrimSpace(r.FormValue("doc_number")),
		SentDate:       r.FormValue("sent_date"),
		OwnerUserID:    ownerID,
		ApproverUserID: approverID,
		Cadence:        r.FormValue("cadence"), ResponseMethod: responseMethod, InternalDeadline: internalDeadline,
		InternalDeadlineTime: internalDeadlineTime, FileHandoff: fileHandoff,
	}

	if !model.ValidDate(basics.SentDate) {
		srv.editAgain(w, r, c, recipients, user, http.StatusBadRequest, "発出日が不正です")
		return
	}
	if err := srv.store.CheckCadenceChange(c, basics.Cadence); err != nil {
		srv.editAgain(w, r, c, recipients, user, http.StatusBadRequest, "定期区分が正しくありません。過去の回と結び付いた案件は単発に戻せません")
		return
	}

	if err := srv.store.CheckFileHandoffChange(c, fileHandoff); err != nil {
		srv.editAgain(w, r, c, recipients, user, http.StatusBadRequest, "提出・最終提出の実体が既にShokaiにあるため、参照標準へ戻せません（実体は削除していません）")
		return
	}

	// --- apply, all of it in one transaction ---------------------
	// Questions, recipients, scalar fields, the deadline history
	// and the audit rows commit together or not at all, against the
	// token of the state this screen showed: another editor's save
	// in between is a 409 with the typed values kept, never a
	// silent overwrite or a half-applied edit.
	oldQuestions, _ := srv.store.ListQuestions(c.ID)
	changes := caseBasicsDiff(srv, c, basics)
	if questionsEdited(oldQuestions, edits) {
		changes = append(changes, fmt.Sprintf("調査項目を更新（%d件→%d件）", len(oldQuestions), len(edits)))
	}
	if recipientsChanged(recipients, recipientOrgs) {
		changes = append(changes, fmt.Sprintf("宛先を更新（%d件→%d件）", len(recipients), len(recipientOrgs)))
	}
	edit := store.CaseEdit{
		ExpectedToken: r.FormValue("edit_token"), Basics: basics, Questions: edits,
		RecipientOrgIDs: recipientOrgs, Deadline: newDeadline, DeadlineTime: newDeadlineTime,
		DeadlineReason: deadlineReason, ActorID: user.ID,
	}
	if len(changes) > 0 {
		edit.Audits = append(edit.Audits, store.AuditRecord{ActorID: user.ID, Action: "case.update",
			EntityType: "case", EntityID: c.ID, Detail: "案件を編集：" + strings.Join(changes, "；")})
	}
	if deadlineChanged {
		edit.DeadlineAudit = &store.AuditRecord{ActorID: user.ID, Action: "case.deadline_change",
			EntityType: "case", EntityID: c.ID,
			Detail: fmt.Sprintf("回答期限を変更：%s → %s（理由：%s）",
				deadlineOrNone(model.DeadlineText(c.Deadline, c.DeadlineTime)),
				deadlineOrNone(model.DeadlineText(newDeadline, newDeadlineTime)), deadlineReason)}
	}
	moved, err := srv.store.ApplyCaseEdit(c.ID, edit)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrStaleState):
			if fresh, e := srv.store.CaseEditToken(c.ID); e == nil {
				r.Form.Set("edit_token", fresh)
			}
			srv.editAgain(w, r, c, recipients, user, http.StatusConflict,
				"この画面を開いたあとに、案件が変更されています。何も保存していません。入力した内容はこの画面に残してあります。別のタブで案件の現在を確認し、必要な部分だけ直してから、もう一度保存してください")
		case errors.Is(err, store.ErrQuestionHasAnswers):
			srv.editAgain(w, r, c, recipients, user, http.StatusBadRequest, "回答（下書きを含む）が既にある調査項目は削除できません。何も保存していません")
		case errors.Is(err, store.ErrRecipientLocked):
			srv.editAgain(w, r, c, recipients, user, http.StatusBadRequest, "送付済みの宛先は除外できません。何も保存していません")
		case errors.Is(err, store.ErrStoredFileBytes):
			srv.editAgain(w, r, c, recipients, user, http.StatusBadRequest, "提出・最終提出の実体が既にShokaiにあるため、参照標準へ戻せません（実体は削除していません）。何も保存していません")
		default:
			fail(w, http.StatusInternalServerError, "案件の保存に失敗しました。何も保存していません")
		}
		return
	}
	if moved {
		updated, _ := srv.store.GetCase(c.ID)
		srv.notifyDeadlineChanged(updated, newDeadline, deadlineReason, user.ID)
	}
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", c.ID), http.StatusSeeOther)
}

// parseOrgUserID parses a user-ID form value and accepts it only
// when the user belongs to orgID (the editor's own organization);
// anything else falls back to the current value.
func parseOrgUserID(srv *Server, raw string, orgID, fallback int64) int64 {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0 // 0 = unassigned (explicit clear or empty select)
	}
	u, err := srv.store.GetUser(id)
	if err != nil || u.OrgID != orgID {
		return fallback
	}
	return id
}

// questionsEdited reports whether the edited question list
// differs from the stored one (content, additions or deletions).
func questionsEdited(old []model.Question, edits []store.QuestionEdit) bool {
	if len(old) != len(edits) {
		return true
	}
	byID := map[int64]model.Question{}
	for _, q := range old {
		byID[q.ID] = q
	}
	for i, e := range edits {
		oq, ok := byID[e.ID]
		if !ok {
			return true
		}
		q := e.Question
		if oq.Label != q.Label || oq.Type != q.Type || oq.Options != q.Options ||
			oq.Required != q.Required || oq.Position != i+1 ||
			oq.Section != q.Section || oq.HelpText != q.HelpText || oq.Example != q.Example ||
			oq.Unit != q.Unit || oq.DecimalPlaces != q.DecimalPlaces ||
			oq.MinValue != q.MinValue || oq.MaxValue != q.MaxValue {
			return true
		}
	}
	return false
}

func recipientsChanged(old []model.Recipient, newOrgIDs []int64) bool {
	if len(old) != len(newOrgIDs) {
		return true
	}
	set := map[int64]bool{}
	for _, id := range newOrgIDs {
		set[id] = true
	}
	for _, r := range old {
		if !set[r.OrgID] {
			return true
		}
	}
	return false
}

// caseBasicsDiff renders the before/after summary of a basics edit
// for the audit log. Long free-text fields （説明・根拠） are noted
// as changed without quoting both versions in full.
func caseBasicsDiff(srv *Server, old model.Case, b store.CaseBasics) []string {
	var out []string
	if old.Title != b.Title {
		out = append(out, fmt.Sprintf("件名：「%s」→「%s」", old.Title, b.Title))
	}
	if old.Description != b.Description {
		out = append(out, "説明を変更")
	}
	if old.Basis != b.Basis {
		out = append(out, "根拠・参考を変更")
	}
	if old.DocNumber != b.DocNumber {
		out = append(out, fmt.Sprintf("文書・依頼番号：「%s」→「%s」", old.DocNumber, b.DocNumber))
	}
	if old.SentDate != b.SentDate {
		out = append(out, fmt.Sprintf("発出日：%s → %s", deadlineOrNone(old.SentDate), deadlineOrNone(b.SentDate)))
	}
	if old.OwnerUserID != b.OwnerUserID {
		out = append(out, fmt.Sprintf("担当者：%s → %s", userNameOrNone(srv, old.OwnerUserID), userNameOrNone(srv, b.OwnerUserID)))
	}
	if old.EffectiveCadence() != b.Cadence {
		label := model.CadenceLabel(b.Cadence)
		if label == "" {
			label = "単発"
		}
		out = append(out, "定期区分："+label)
	}
	if old.InternalDeadline != b.InternalDeadline || old.InternalDeadlineTime != b.InternalDeadlineTime {
		out = append(out, fmt.Sprintf("内部期限：%s → %s", deadlineOrNone(old.InternalDeadlineText()), deadlineOrNone(model.DeadlineText(b.InternalDeadline, b.InternalDeadlineTime))))
	}
	if b.FileHandoff != "" && old.FileHandoff != b.FileHandoff {
		out = append(out, "ファイルの受け渡し："+model.FileHandoffLabel(b.FileHandoff))
	}
	if old.ApproverUserID != b.ApproverUserID {
		out = append(out, fmt.Sprintf("承認者（記録のみ）：%s → %s", userNameOrNone(srv, old.ApproverUserID), userNameOrNone(srv, b.ApproverUserID)))
	}
	return out
}

func userNameOrNone(srv *Server, id int64) string {
	if id <= 0 {
		return "（未設定）"
	}
	if u, err := srv.store.GetUser(id); err == nil {
		return u.Name
	}
	return fmt.Sprintf("#%d", id)
}

func deadlineOrNone(d string) string {
	if d == "" {
		return "（未設定）"
	}
	return d
}

// --- Deadline change on an issued case (D-05) ----------------------------

// changeDeadline handles POST /cases/{id}/deadline: the sending
// organization's direct deadline change on an issued case. A
// reason is mandatory; the change and its history row are written
// by the store in one transaction.
func (srv *Server) changeDeadline(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseInvolved(id, user.OrgID)
	if err != nil || !caseOwnedByOrg(c, nil, user.OrgID) {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	if c.Direction == model.DirectionOutgoing && c.Status == model.CaseDraft {
		fail(w, http.StatusBadRequest, "下書きの期限は編集画面で変更してください")
		return
	}
	if c.IsTerminal() {
		fail(w, http.StatusBadRequest, "締切・提出済み・中止・無効の案件の期限は変更できません")
		return
	}
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	reason := strings.TrimSpace(r.FormValue("reason"))
	if reason == "" {
		fail(w, http.StatusBadRequest, "期限の変更には理由が必要です（理由は変更履歴に残ります）")
		return
	}
	newDeadline := r.FormValue("deadline")
	newTime := r.FormValue("deadline_time")
	if _, present := r.Form["deadline_time"]; !present {
		newTime = c.DeadlineTime
	}
	if !model.ValidDate(newDeadline) || !model.ValidClock(newTime) {
		fail(w, http.StatusBadRequest, "期限の日付・時刻が不正です")
		return
	}
	old, err := srv.store.ChangeDeadlineWithTime(id, newDeadline, newTime, user.ID, reason)
	if errors.Is(err, store.ErrDeadlineUnchanged) {
		http.Redirect(w, r, fmt.Sprintf("/cases/%d", id), http.StatusSeeOther)
		return
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "期限の変更に失敗しました")
		return
	}
	_ = srv.store.Audit(user.ID, "case.deadline_change", "case", id,
		fmt.Sprintf("回答期限を変更：%s → %s（理由：%s）",
			deadlineOrNone(model.DeadlineText(old, c.DeadlineTime)), deadlineOrNone(model.DeadlineText(newDeadline, newTime)), reason))
	updated, _ := srv.store.GetCase(id)
	srv.notifyDeadlineChanged(updated, newDeadline, reason, user.ID)
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", id), http.StatusSeeOther)
}

// notifyDeadlineChanged informs every recipient organization's
// workers that the case's deadline moved.
func (srv *Server) notifyDeadlineChanged(c model.Case, newDeadline, reason string, actorID int64) {
	recipients, err := srv.store.ListRecipients(c.ID)
	if err != nil {
		return
	}
	body := fmt.Sprintf("照会「%s」の回答期限が %s に変更されました（理由：%s）",
		c.Title, deadlineOrNone(newDeadline), reason)
	for _, rec := range recipients {
		srv.notifyUsers(srv.orgWorkers(rec.OrgID), c.ID, model.NotifyDeadlineReminder, body, actorID)
	}
}

// --- Extension requests （延長依頼， 3.2 / D-05) ----------------------------

// requestExtension handles POST /cases/{id}/recipients/{rid}/extension:
// a recipient organization asks the sender to extend the deadline
// of its assignment. The request is a record with a minimal
// decision flow (see DecideExtensionRequest); the deadline itself
// moves only on approval.
func (srv *Server) requestExtension(w http.ResponseWriter, r *http.Request) {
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
	c, err := srv.store.GetCaseInvolved(caseID, user.OrgID)
	if err != nil {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	rec, err := srv.store.GetRecipient(rid)
	if err != nil || rec.CaseID != caseID || rec.OrgID != user.OrgID {
		fail(w, http.StatusNotFound, "宛先が見つかりません")
		return
	}
	if c.Kind != model.CaseKindInternal {
		fail(w, http.StatusNotFound, "宛先が見つかりません")
		return
	}
	if !c.IsOpenForWork() || model.RecipientIsResolved(rec.Status) {
		fail(w, http.StatusBadRequest, "この案件・担当先では延長依頼できません")
		return
	}
	if c.Deadline == "" {
		fail(w, http.StatusBadRequest, "期限が設定されていない案件には延長依頼できません")
		return
	}
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	requested := r.FormValue("requested_deadline")
	if _, err := time.Parse("2006-01-02", requested); err != nil {
		fail(w, http.StatusBadRequest, "希望する新しい期限を入力してください")
		return
	}
	reason := strings.TrimSpace(r.FormValue("reason"))
	if reason == "" {
		fail(w, http.StatusBadRequest, "延長依頼には理由が必要です")
		return
	}
	if _, err := srv.store.CreateExtensionRequest(caseID, rid, user.ID, requested, reason); err != nil {
		if errors.Is(err, store.ErrExtensionPending) {
			fail(w, http.StatusBadRequest, "この宛先には既に未決定の延長依頼があります")
			return
		}
		fail(w, http.StatusInternalServerError, "延長依頼の保存に失敗しました")
		return
	}
	_ = srv.store.Audit(user.ID, "case.extension_request", "case", caseID,
		"期限延長が依頼されました")
	srv.notifyExtensionRequested(c, rec, requested, reason, user.ID)
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
}

// notifyExtensionRequested informs the sender organization's
// workers (and the case owner) of a new extension request.
func (srv *Server) notifyExtensionRequested(c model.Case, rec model.Recipient, requested, reason string, actorID int64) {
	ids := srv.orgWorkers(c.OwnerOrgID)
	if c.OwnerUserID > 0 {
		ids = append(ids, c.OwnerUserID)
	}
	_ = reason
	body := fmt.Sprintf("%sが照会「%s」の期限延長を依頼しました（現在 %s → 希望 %s）", rec.OrgName, c.Title, c.Deadline, requested)
	srv.notifyUsers(ids, c.ID, model.NotifyExtensionAsked, body, actorID)
}

// decideExtension handles POST /cases/{id}/extensions/{eid}/decision:
// the sender organization approves or rejects a pending request.
// Approval applies the requested deadline through the D-05 history
// mechanism (store.DecideExtensionRequest).
func (srv *Server) decideExtension(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleStaff) {
		return
	}
	caseID, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	eid, err := pathID(r, "eid")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な依頼IDです")
		return
	}
	user := currentUser(r)
	c, err := srv.store.GetCaseInvolved(caseID, user.OrgID)
	if err != nil || !caseOwnedByOrg(c, nil, user.OrgID) {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	if c.IsTerminal() {
		fail(w, http.StatusBadRequest, "締切・提出済み・中止・無効の案件では延長依頼を決定できません")
		return
	}
	ext, err := srv.store.GetExtensionRequest(eid)
	if err != nil || ext.CaseID != caseID {
		fail(w, http.StatusNotFound, "延長依頼が見つかりません")
		return
	}
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	approve := r.FormValue("decision") == "approve"
	note := strings.TrimSpace(r.FormValue("note"))
	decided, err := srv.store.DecideExtensionRequest(eid, approve, user.ID, note)
	if err != nil {
		if errors.Is(err, store.ErrExtensionDecided) {
			fail(w, http.StatusBadRequest, "この延長依頼は既に決定済みです")
			return
		}
		fail(w, http.StatusInternalServerError, "延長依頼の決定に失敗しました")
		return
	}
	action := "case.extension_rejected"
	verb := "却下"
	if approve {
		action = "case.extension_approved"
		verb = "承認"
	}
	_ = verb
	detail := "期限延長依頼が決定されました"
	_ = srv.store.Audit(user.ID, action, "case", caseID, detail)
	srv.notifyExtensionDecided(c, decided, user.ID)
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
}

// notifyExtensionDecided informs the requesting organization's
// workers of the decision.
func (srv *Server) notifyExtensionDecided(c model.Case, ext model.ExtensionRequest, actorID int64) {
	rec, err := srv.store.GetRecipient(ext.CaseRecipientID)
	if err != nil {
		return
	}
	var body string
	if ext.Status == model.ExtensionApproved {
		body = fmt.Sprintf("照会「%s」の期限延長依頼が承認されました（新期限：%s）", c.Title, ext.RequestedDeadline)
	} else {
		body = fmt.Sprintf("照会「%s」の期限延長依頼が却下されました", c.Title)
	}
	srv.notifyUsers(srv.orgWorkers(rec.OrgID), c.ID, model.NotifyExtensionDecided, body, actorID)
}
