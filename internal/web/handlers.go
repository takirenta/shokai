package web

import (
	"fmt"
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

type caseListData struct {
	Cases     []model.Case
	Direction string
}

func (srv *Server) listCases(w http.ResponseWriter, r *http.Request) {
	dir := r.URL.Query().Get("direction")
	if dir != model.DirectionOutgoing && dir != model.DirectionIncoming {
		dir = ""
	}
	user := currentUser(r)
	cases, err := srv.store.ListCases(dir, user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "案件一覧の取得に失敗しました")
		return
	}
	srv.render(w, r, "cases.html", "案件一覧", caseListData{Cases: cases, Direction: dir})
}

// --- Board (Kanban) ------------------------------------------------------

type boardColumn struct {
	Status string
	Label  string
	Cases  []model.Case
}

type boardData struct {
	Direction string
	Columns   []boardColumn
}

// board renders cases as cards in status columns, Jira-board style.
// Columns follow the workflow of the selected direction.
func (srv *Server) board(w http.ResponseWriter, r *http.Request) {
	dir := r.URL.Query().Get("direction")
	if dir != model.DirectionIncoming {
		dir = model.DirectionOutgoing
	}
	user := currentUser(r)
	cases, err := srv.store.ListCases(dir, user.OrgID, user.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "案件一覧の取得に失敗しました")
		return
	}
	var statuses []string
	if dir == model.DirectionOutgoing {
		statuses = []string{model.CaseDraft, model.CaseSent, model.CaseClosed}
	} else {
		statuses = []string{model.CaseNotStarted, model.CaseInProgress, model.CaseInReview, model.CaseAnswered}
	}
	cols := make([]boardColumn, len(statuses))
	for i, st := range statuses {
		cols[i] = boardColumn{Status: st, Label: model.CaseStatusLabel(dir, st)}
	}
	for _, c := range cases {
		for i := range cols {
			if cols[i].Status == c.Status {
				cols[i].Cases = append(cols[i].Cases, c)
				break
			}
		}
	}
	srv.render(w, r, "board.html", "ボード", boardData{Direction: dir, Columns: cols})
}

// --- Create case ---------------------------------------------------------

type newCaseData struct {
	Organizations []model.Organization
	Error         string
}

func (srv *Server) newCaseForm(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleSender) {
		return
	}
	orgs, err := srv.store.ListOrganizations()
	if err != nil {
		fail(w, http.StatusInternalServerError, "組織一覧の取得に失敗しました")
		return
	}
	srv.render(w, r, "case_new.html", "案件を作成", newCaseData{Organizations: orgs})
}

func (srv *Server) createCase(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleSender) {
		return
	}
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	user := currentUser(r)

	direction := r.FormValue("direction")
	if direction != model.DirectionOutgoing && direction != model.DirectionIncoming {
		direction = model.DirectionOutgoing
	}
	title := strings.TrimSpace(r.FormValue("title"))
	if title == "" {
		orgs, _ := srv.store.ListOrganizations()
		srv.render(w, r, "case_new.html", "案件を作成", newCaseData{
			Organizations: orgs, Error: "件名は必須です",
		})
		return
	}

	// Sender: for outgoing cases the sender is the current user's
	// organization; for incoming cases it is the organization that
	// sent the inquiry to us.
	senderOrg := user.OrgID
	status := model.CaseSent
	if direction == model.DirectionIncoming {
		if id, err := strconv.ParseInt(r.FormValue("sender_org_id"), 10, 64); err == nil && id > 0 {
			senderOrg = id
		}
		status = model.CaseNotStarted
	} else if r.FormValue("as_draft") != "" {
		status = model.CaseDraft
	}

	// Questions: the form provides a fixed number of rows; empty rows
	// are skipped.
	var questions []model.Question
	for i := 1; i <= 5; i++ {
		label := strings.TrimSpace(r.FormValue(fmt.Sprintf("q%d_label", i)))
		if label == "" {
			continue
		}
		qtype := r.FormValue(fmt.Sprintf("q%d_type", i))
		switch qtype {
		case model.QuestionText, model.QuestionNumber, model.QuestionSelect, model.QuestionFree:
		default:
			qtype = model.QuestionText
		}
		questions = append(questions, model.Question{
			Label:    label,
			Type:     qtype,
			Options:  strings.TrimSpace(r.FormValue(fmt.Sprintf("q%d_options", i))),
			Required: r.FormValue(fmt.Sprintf("q%d_required", i)) != "",
		})
	}

	// Recipients: for outgoing cases, the checked organizations; for
	// incoming cases, our own organization is the sole recipient.
	var recipients []int64
	if direction == model.DirectionIncoming {
		recipients = []int64{user.OrgID}
	} else {
		for _, v := range r.Form["recipient_org_id"] {
			if id, err := strconv.ParseInt(v, 10, 64); err == nil && id > 0 && id != senderOrg {
				recipients = append(recipients, id)
			}
		}
	}

	caseID, err := srv.store.CreateCase(store.NewCase{
		Direction:    direction,
		Title:        title,
		Description:  strings.TrimSpace(r.FormValue("description")),
		SenderOrgID:  senderOrg,
		OwnerUserID:  user.ID,
		Deadline:     r.FormValue("deadline"),
		Status:       status,
		Questions:    questions,
		RecipientOrg: recipients,
	})
	if err != nil {
		fail(w, http.StatusInternalServerError, "案件の作成に失敗しました")
		return
	}
	_ = srv.store.Audit(user.ID, "case.create", "case", caseID,
		fmt.Sprintf("%s案件「%s」を作成", model.DirectionLabel(direction), title))
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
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
}

type caseDetailData struct {
	Case        model.Case
	Questions   []model.Question
	Recipients  []model.Recipient
	MyRecipient *model.Recipient // recipient row for the current user's org, if any
	Activity    []activityItem

	// Watchers （関係者， C-09). WatcherCandidates is populated only
	// when the current user may manage watchers (see watchers.go).
	Watchers          []model.Watcher
	WatcherCandidates []model.WatcherCandidate
	CanManageWatchers bool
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
	data := caseDetailData{Case: c, Questions: questions, Recipients: recipients}
	for i := range recipients {
		if recipients[i].OrgID == user.OrgID {
			data.MyRecipient = &recipients[i]
			break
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
		data.Activity = append(data.Activity, activityItem{
			Time: cm.CreatedAt, Actor: cm.AuthorName, Kind: "comment", Text: cm.Body,
		})
	}
	for _, e := range logs {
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
	srv.render(w, r, "case_detail.html", c.Title, data)
}

// addComment handles POST /cases/{id}/comments.
func (srv *Server) addComment(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleSender, model.RoleResponder) {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		fail(w, http.StatusBadRequest, "不正な案件IDです")
		return
	}
	// Commenting is a write: watcher access alone is not enough —
	// the user's organization must be involved (GetCaseInvolved).
	if _, err := srv.store.GetCaseInvolved(id, currentUser(r).OrgID); err != nil {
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
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", id), http.StatusSeeOther)
}

func (srv *Server) updateCaseStatus(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleSender, model.RoleResponder) {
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
		allowed = map[string]bool{model.CaseDraft: true, model.CaseSent: true, model.CaseClosed: true}
	} else {
		allowed = map[string]bool{model.CaseNotStarted: true, model.CaseInProgress: true, model.CaseInReview: true, model.CaseAnswered: true}
	}
	if !allowed[status] {
		fail(w, http.StatusBadRequest, "不正なステータスです")
		return
	}
	if err := srv.store.UpdateCaseStatus(id, status); err != nil {
		fail(w, http.StatusInternalServerError, "ステータスの更新に失敗しました")
		return
	}
	user := currentUser(r)
	_ = srv.store.Audit(user.ID, "case.status", "case", id,
		fmt.Sprintf("ステータスを「%s」に変更", model.CaseStatusLabel(c.Direction, status)))
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", id), http.StatusSeeOther)
}

// --- Answering ---------------------------------------------------------------

type answerData struct {
	Case      model.Case
	Recipient model.Recipient
	Questions []model.Question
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
}

// answerEditable reports whether a recipient in the given status
// may save drafts and submit.
func answerEditable(status string) bool {
	switch status {
	case model.RecipientSent, model.RecipientDrafting, model.RecipientReturned:
		return true
	}
	return false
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
	if rec.OrgID != user.OrgID {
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
		Case:      c,
		Recipient: rec,
		Questions: questions,
		Answers:   map[int64]string{},
		Submitted: map[int64]string{},
		Drafts:    map[int64]bool{},
		Editable:  answerEditable(rec.Status),
	}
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
//	              become the submitted answers and the recipient
//	              status becomes 回答済.
func (srv *Server) submitAnswer(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, model.RoleAdmin, model.RoleSender, model.RoleResponder) {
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
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "フォームの解析に失敗しました")
		return
	}
	values := map[int64]string{}
	for _, q := range data.Questions {
		values[q.ID] = strings.TrimSpace(r.FormValue(fmt.Sprintf("q_%d", q.ID)))
	}
	user := currentUser(r)

	if r.FormValue("action") == "draft" {
		if err := srv.store.SaveDraftAnswers(data.Recipient.ID, values); err != nil {
			fail(w, http.StatusInternalServerError, "下書きの保存に失敗しました")
			return
		}
		if data.Recipient.Status != model.RecipientDrafting {
			if err := srv.store.UpdateRecipientStatus(data.Recipient.ID, model.RecipientDrafting); err != nil {
				fail(w, http.StatusInternalServerError, "ステータスの更新に失敗しました")
				return
			}
		}
		// For incoming cases, a first draft moves the case itself
		// from 未着手 to 作成中.
		if data.Case.Direction == model.DirectionIncoming && data.Case.Status == model.CaseNotStarted {
			_ = srv.store.UpdateCaseStatus(data.Case.ID, model.CaseInProgress)
		}
		_ = srv.store.Audit(user.ID, "recipient.answer_draft", "case", data.Case.ID,
			fmt.Sprintf("%s が回答を下書き保存", data.Recipient.OrgName))
		http.Redirect(w, r, fmt.Sprintf("/cases/%d", data.Case.ID), http.StatusSeeOther)
		return
	}

	if err := srv.store.SubmitAnswers(data.Recipient.ID, values); err != nil {
		fail(w, http.StatusInternalServerError, "回答の保存に失敗しました")
		return
	}
	if err := srv.store.UpdateRecipientStatus(data.Recipient.ID, model.RecipientAnswered); err != nil {
		fail(w, http.StatusInternalServerError, "ステータスの更新に失敗しました")
		return
	}
	// For incoming cases, answering completes the case itself.
	if data.Case.Direction == model.DirectionIncoming {
		_ = srv.store.UpdateCaseStatus(data.Case.ID, model.CaseAnswered)
	}
	_ = srv.store.Audit(user.ID, "recipient.answer", "case", data.Case.ID,
		fmt.Sprintf("%s が回答を提出", data.Recipient.OrgName))
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", data.Case.ID), http.StatusSeeOther)
}

// --- Recipient status (sender-side review flow) -------------------------------

func (srv *Server) updateRecipientStatus(w http.ResponseWriter, r *http.Request) {
	// Sender-side review flow （確認中/差し戻し/完了）: 発照会担当 and
	// 管理者 only (architecture doc §3.2).
	if !requireRole(w, r, model.RoleAdmin, model.RoleSender) {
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
	status := r.FormValue("status")
	switch status {
	case model.RecipientReviewing, model.RecipientReturned, model.RecipientDone, model.RecipientSent:
	default:
		fail(w, http.StatusBadRequest, "不正なステータスです")
		return
	}
	rec, err := srv.store.GetRecipient(rid)
	if err != nil || rec.CaseID != caseID {
		fail(w, http.StatusNotFound, "宛先が見つかりません")
		return
	}
	// Reviewing answers is the sending organization's job: the case
	// must be visible to the user (U-03) and sent by their own
	// organization. Anything else is a 404, as if the case did not
	// exist.
	user := currentUser(r)
	c, err := srv.store.GetCaseVisible(caseID, user.OrgID, user.ID)
	if err != nil || c.SenderOrgID != user.OrgID {
		fail(w, http.StatusNotFound, "案件が見つかりません")
		return
	}
	if err := srv.store.UpdateRecipientStatus(rid, status); err != nil {
		fail(w, http.StatusInternalServerError, "ステータスの更新に失敗しました")
		return
	}
	_ = srv.store.Audit(user.ID, "recipient.status", "case", caseID,
		fmt.Sprintf("%s のステータスを「%s」に変更", rec.OrgName, model.RecipientStatusLabel(status)))
	http.Redirect(w, r, fmt.Sprintf("/cases/%d", caseID), http.StatusSeeOther)
}

// --- Aggregation ---------------------------------------------------------------

type aggregateData struct {
	Case       model.Case
	Questions  []model.Question
	Recipients []model.Recipient
	// Values[recipientID][questionID] = answer value
	Values map[int64]map[int64]string
	// SelectCounts[questionID][option] = count
	SelectCounts map[int64]map[string]int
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
	data := aggregateData{
		Case:         c,
		Questions:    questions,
		Recipients:   recipients,
		Values:       map[int64]map[int64]string{},
		SelectCounts: map[int64]map[string]int{},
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
		if q.Type != model.QuestionSelect {
			continue
		}
		counts := map[string]int{}
		for _, a := range answers {
			if a.QuestionID == q.ID && a.Value != "" {
				counts[a.Value]++
			}
		}
		data.SelectCounts[q.ID] = counts
	}
	srv.render(w, r, "aggregate.html", "集計："+c.Title, data)
}

// --- Audit log -------------------------------------------------------------------

type auditData struct {
	Entries []model.AuditEntry
}

func (srv *Server) auditLog(w http.ResponseWriter, r *http.Request) {
	// The audit log is admin-only (architecture doc §5.1).
	if !requireRole(w, r, model.RoleAdmin) {
		return
	}
	entries, err := srv.store.ListAudit(100)
	if err != nil {
		fail(w, http.StatusInternalServerError, "監査ログの取得に失敗しました")
		return
	}
	srv.render(w, r, "audit.html", "監査ログ", auditData{Entries: entries})
}
