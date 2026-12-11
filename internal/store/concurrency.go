package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"shokai/internal/model"
)

// Concurrency guards for screens a person may leave open while
// somebody else works. Tokens are not authority (the web layer still
// checks who may act): they name the exact state the screen showed,
// and the write re-reads that state inside its BEGIN IMMEDIATE
// transaction. A mismatch is a conflict to show the person, never a
// reason to silently overwrite the newer work.

var ErrStaleState = errors.New("state changed since the screen was shown")
var ErrRecipientNotEditable = errors.New("recipient is not editable in its current state")

// RecipientState is what a review decision was made about: the row
// status and the latest version on each submission axis. A plain
// submitted-or-not boolean let an unseen version 2 be completed on
// the strength of version 1.
type RecipientState struct {
	Status            string
	SubmissionVersion int
	FormVersion       int
	HasResponse       bool
}

func (s RecipientState) Token() string {
	return fmt.Sprintf("%s.%d.%d.%d", s.Status, s.SubmissionVersion, s.FormVersion, boolInt(s.HasResponse))
}

func ParseRecipientState(token string) (RecipientState, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 4 || parts[0] == "" {
		return RecipientState{}, ErrStaleState
	}
	var out RecipientState
	out.Status = parts[0]
	var err error
	if out.SubmissionVersion, err = strconv.Atoi(parts[1]); err != nil || out.SubmissionVersion < 0 {
		return RecipientState{}, ErrStaleState
	}
	if out.FormVersion, err = strconv.Atoi(parts[2]); err != nil || out.FormVersion < 0 {
		return RecipientState{}, ErrStaleState
	}
	if parts[3] != "0" && parts[3] != "1" {
		return RecipientState{}, ErrStaleState
	}
	out.HasResponse = parts[3] == "1"
	return out, nil
}

func recipientStatesQ(q querier, caseID int64) (map[int64]RecipientState, error) {
	rows, err := q.Query(`SELECT r.id, r.status,
		COALESCE((SELECT MAX(version) FROM submissions WHERE case_recipient_id=r.id),0),
		COALESCE((SELECT MAX(version) FROM form_submissions WHERE case_recipient_id=r.id),0),
		EXISTS (SELECT 1 FROM submissions WHERE case_recipient_id=r.id)
		 OR EXISTS (SELECT 1 FROM answers WHERE case_recipient_id=r.id AND value<>'')
		FROM case_recipients r WHERE r.case_id=?`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]RecipientState{}
	for rows.Next() {
		var id int64
		var st RecipientState
		var has int
		if err := rows.Scan(&id, &st.Status, &st.SubmissionVersion, &st.FormVersion, &has); err != nil {
			return nil, err
		}
		st.HasResponse = has != 0
		out[id] = st
	}
	return out, rows.Err()
}

// CaseRecipientStates returns the review state of every row of a case.
func (s *Store) CaseRecipientStates(caseID int64) (map[int64]RecipientState, error) {
	return recipientStatesQ(s.db, caseID)
}

func recipientStateQ(q querier, recipientID int64) (int64, RecipientState, error) {
	var caseID int64
	if err := q.QueryRow(`SELECT case_id FROM case_recipients WHERE id=?`, recipientID).Scan(&caseID); err != nil {
		return 0, RecipientState{}, err
	}
	states, err := recipientStatesQ(q, caseID)
	if err != nil {
		return 0, RecipientState{}, err
	}
	st, ok := states[recipientID]
	if !ok {
		return 0, RecipientState{}, sql.ErrNoRows
	}
	return caseID, st, nil
}

// recipientEditableQ applies model.SubmissionEditable to rows read
// on q — inside the write transaction on write paths, so a case
// closed or a row completed after the web check still refuses.
func recipientEditableQ(q querier, recipientID int64, proxy bool) error {
	var c model.Case
	var rec model.Recipient
	var archived sql.NullString
	err := q.QueryRow(`SELECT c.id,c.direction,c.kind,c.status,c.response_method,c.archived_at,r.id,r.case_id,r.org_id,r.status
		FROM case_recipients r JOIN cases c ON c.id=r.case_id WHERE r.id=?`, recipientID).
		Scan(&c.ID, &c.Direction, &c.Kind, &c.Status, &c.ResponseMethod, &archived, &rec.ID, &rec.CaseID, &rec.OrgID, &rec.Status)
	if err != nil {
		return err
	}
	if archived.Valid && archived.String != "" {
		return ErrCaseArchived
	}
	if !model.SubmissionEditable(c, rec, proxy) {
		return ErrRecipientNotEditable
	}
	return nil
}

func caseOpenQ(q querier, caseID int64) error {
	var status string
	var archived sql.NullString
	if err := q.QueryRow(`SELECT status,archived_at FROM cases WHERE id=?`, caseID).Scan(&status, &archived); err != nil {
		return err
	}
	if archived.Valid && archived.String != "" {
		return ErrCaseArchived
	}
	c := model.Case{Status: status}
	if !c.IsOpenForWork() {
		return ErrRecipientNotEditable
	}
	return nil
}

// AnswerToken names everything an answer screen showed that a draft
// or form submission could overwrite: case and row status, the
// question definitions, the latest form version, and every submitted
// and draft value (draft presence included, so an empty draft counts).
func (s *Store) AnswerToken(recipientID int64) (string, error) {
	return answerTokenQ(s.db, recipientID)
}

func answerTokenQ(q querier, recipientID int64) (string, error) {
	var caseID int64
	var caseStatus, method, recStatus string
	var archived sql.NullString
	var formVersion int
	if err := q.QueryRow(`SELECT c.id,c.status,c.response_method,c.archived_at,r.status,
		COALESCE((SELECT MAX(version) FROM form_submissions WHERE case_recipient_id=r.id),0)
		FROM case_recipients r JOIN cases c ON c.id=r.case_id WHERE r.id=?`, recipientID).
		Scan(&caseID, &caseStatus, &method, &archived, &recStatus, &formVersion); err != nil {
		return "", err
	}
	questions, err := listQuestionsQ(q, caseID)
	if err != nil {
		return "", err
	}
	rows, err := q.Query(`SELECT question_id,value,draft_value FROM answers
		WHERE case_recipient_id=? ORDER BY question_id`, recipientID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	type answer struct {
		QuestionID int64
		Value      string
		Draft      *string
	}
	var answers []answer
	for rows.Next() {
		var a answer
		var draft sql.NullString
		if err := rows.Scan(&a.QuestionID, &a.Value, &draft); err != nil {
			return "", err
		}
		if draft.Valid {
			v := draft.String
			a.Draft = &v
		}
		answers = append(answers, a)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return planFingerprint([]any{caseID, caseStatus, method, archived.String, recStatus, formVersion, questions, answers}), nil
}

func checkAnswerTokenQ(q querier, recipientID int64, expected string) error {
	if expected == "" {
		return ErrStaleState
	}
	now, err := answerTokenQ(q, recipientID)
	if err != nil {
		return err
	}
	if now != expected {
		return ErrStaleState
	}
	return nil
}

// CaseEditToken names the whole editable definition: scalar fields
// and deadline, status and archive state, questions, and recipient
// rows. Joined display names are deliberately left out — a unit
// rename is not another editor's case edit.
func (s *Store) CaseEditToken(caseID int64) (string, error) { return caseEditTokenQ(s.db, caseID) }

func caseEditTokenQ(q querier, caseID int64) (string, error) {
	c, err := scanCase(q.QueryRow(caseSelect+` WHERE c.id = ?`, caseID))
	if err != nil {
		return "", err
	}
	questions, err := listQuestionsQ(q, caseID)
	if err != nil {
		return "", err
	}
	recipients, err := listRecipientsQ(q, caseID)
	if err != nil {
		return "", err
	}
	type row struct {
		ID, OrgID, Assigned int64
		Status              string
	}
	rows := make([]row, len(recipients))
	for i, r := range recipients {
		rows[i] = row{r.ID, r.OrgID, r.AssignedUserID, r.Status}
	}
	return planFingerprint([]any{
		c.ID, c.Direction, c.Kind, c.OwnerOrgID, c.Title, c.Description, c.SenderOrgID,
		c.OwnerUserID, c.Deadline, c.InternalDeadline, c.DeadlineTime, c.InternalDeadlineTime,
		c.LinksAllowed, c.FileHandoff, c.ResponseMethod, c.Status, c.Basis, c.DocNumber,
		c.SentDate, c.ApproverUserID, c.PreviousCaseID, c.SeriesID, c.IsPeriodic, c.Cadence,
		c.DeadlineAnchorDay, c.InternalDeadlineAnchorDay, c.StatusReason,
		c.ArchivedAt, questions, rows,
	}), nil
}

// CaseEdit is one whole edit-screen save.
type CaseEdit struct {
	ExpectedToken   string
	Basics          CaseBasics
	Questions       []QuestionEdit
	RecipientOrgIDs []int64
	Deadline        string
	DeadlineTime    string
	DeadlineReason  string
	ActorID         int64
	Audits          []AuditRecord // case.update, composed by the web layer
	DeadlineAudit   *AuditRecord  // written only when the deadline moves
}

// ApplyCaseEdit saves questions, recipients, scalar fields, the
// deadline history and the audit rows in one transaction, or none
// of them. The editable state is re-checked in the transaction too:
// a case issued or closed after the screen was shown is a conflict,
// not an edit. It reports whether the deadline moved.
func (s *Store) ApplyCaseEdit(caseID int64, e CaseEdit) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := ensureCaseWritable(tx, caseID); err != nil {
		return false, err
	}
	c, err := scanCase(tx.QueryRow(caseSelect+` WHERE c.id = ?`, caseID))
	if err != nil {
		return false, err
	}
	editable := c.Status == model.CaseNotStarted || c.Status == model.CaseInProgress
	if c.Direction == model.DirectionOutgoing {
		editable = c.Status == model.CaseDraft
	}
	if !editable {
		return false, ErrStaleState
	}
	if e.ExpectedToken == "" {
		return false, ErrStaleState
	}
	now, err := caseEditTokenQ(tx, caseID)
	if err != nil {
		return false, err
	}
	if now != e.ExpectedToken {
		return false, ErrStaleState
	}
	if e.Basics.ResponseMethod != c.ResponseMethod {
		var n int
		if err := tx.QueryRow(`SELECT
			(SELECT COUNT(*) FROM answers a JOIN case_recipients r ON r.id=a.case_recipient_id WHERE r.case_id=?) +
			(SELECT COUNT(*) FROM submissions x JOIN case_recipients r ON r.id=x.case_recipient_id WHERE r.case_id=?)`,
			caseID, caseID).Scan(&n); err != nil {
			return false, err
		}
		if n > 0 {
			return false, ErrStaleState
		}
	}
	if err := replaceQuestionsQ(tx, caseID, e.Questions); err != nil {
		return false, err
	}
	if err := replaceRecipientsQ(tx, caseID, e.RecipientOrgIDs); err != nil {
		return false, err
	}
	if err := updateCaseBasicsQ(tx, caseID, e.Basics); err != nil {
		return false, err
	}
	for _, a := range e.Audits {
		if err := s.writeAudit(tx, a); err != nil {
			return false, err
		}
	}
	deadlineTime := e.DeadlineTime
	if e.Deadline == "" || !model.ValidClock(deadlineTime) {
		deadlineTime = ""
	}
	moved := e.Deadline != c.Deadline || deadlineTime != c.DeadlineTime
	if moved {
		if strings.TrimSpace(e.DeadlineReason) == "" {
			return false, ErrStaleState
		}
		if _, err := applyDeadlineChangeTime(tx, caseID, e.Deadline, deadlineTime, e.ActorID,
			e.DeadlineReason, model.DeadlineChangeDirect, 0); err != nil {
			return false, err
		}
		if e.DeadlineAudit != nil {
			if err := s.writeAudit(tx, *e.DeadlineAudit); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return moved, nil
}
