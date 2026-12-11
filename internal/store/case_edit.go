package store

import (
	"database/sql"
	"errors"
	"fmt"

	"shokai/internal/model"
)

// Case editing (C-01/C-02) and deadline management (D-05).
//
// Edit-state rule (enforced by the web layer, documented here
// because the store functions assume it): the full edit screen is
// available only while a case is still in its own organization's
// hands — outgoing cases in 下書き， incoming cases in 未着手/作成中.
// Questions and recipients can therefore only change before 発出，
// which is what makes the replace operations below safe:
//   * ReplaceQuestions works on question IDs, not positions, so
//     answers (including drafts) stay attached to the question
//     they were written for; a question row is deleted only when
//     it has no answers at all.
//   * ReplaceRecipients removes a recipient row only while it is
//     still 未送付 (not_sent).
//
// Deadline changes are NOT part of the free-form edit state: every
// change of cases.deadline on an existing case goes through
// ChangeDeadline / DecideExtensionRequest, which require a reason
// and write a deadline_changes history row in the same transaction
// (D-05).

// ErrQuestionHasAnswers is returned by ReplaceQuestions when a
// question that would be removed already has answers.
var ErrQuestionHasAnswers = errors.New("answers exist for a question to remove")

// ErrRecipientLocked is returned by ReplaceRecipients when a
// recipient that would be removed is no longer 未送付.
var ErrRecipientLocked = errors.New("recipient already sent")

// ErrExtensionPending is returned when an assignment already has
// an undecided extension request.
var ErrExtensionPending = errors.New("extension request already pending")

// ErrExtensionDecided is returned when deciding a request that is
// no longer pending.
var ErrExtensionDecided = errors.New("extension request already decided")

// ErrDeadlineUnchanged is returned by ChangeDeadline when the new
// deadline equals the current one (nothing to record).
var ErrDeadlineUnchanged = errors.New("deadline unchanged")

// ErrStoredFileBytes: an upload-exception case already holds
// submission/final bytes, so it cannot be relabelled reference-only.
var ErrStoredFileBytes = errors.New("case already holds stored submission or final file bytes")

// CaseBasics carries the scalar case fields the edit screen may
// change (everything except status, questions, recipients and the
// deadline, which have their own paths).
type CaseBasics struct {
	Title                string
	Description          string
	Basis                string // 根拠 (C-02)
	DocNumber            string // 文書番号 (C-02)
	SentDate             string // 発出日； "" clears it
	OwnerUserID          int64  // 担当者； 0 clears it
	ApproverUserID       int64  // 承認者 (C-02); 0 clears it
	IsPeriodic           bool   // legacy flag: true with no Cadence means annual
	Cadence              string
	InternalDeadline     string
	ResponseMethod       string
	InternalDeadlineTime string
	// LinksAllowed nil = keep the retired compatibility value.
	LinksAllowed *bool
	// FileHandoff "" = keep the current policy.
	FileHandoff string
}

// UpdateCaseBasics overwrites a case's scalar fields.
func (s *Store) UpdateCaseBasics(caseID int64, b CaseBasics) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := updateCaseBasicsQ(tx, caseID, b); err != nil {
		return err
	}
	return tx.Commit()
}

func updateCaseBasicsQ(q querier, caseID int64, b CaseBasics) error {
	if err := ensureCaseWritable(q, caseID); err != nil {
		return err
	}
	var sentDate, owner, approver, internalDeadline any
	if b.InternalDeadline != "" {
		internalDeadline = b.InternalDeadline
	}
	if b.SentDate != "" {
		sentDate = b.SentDate
	}
	if b.OwnerUserID > 0 {
		owner = b.OwnerUserID
	}
	if b.ApproverUserID > 0 {
		approver = b.ApproverUserID
	}
	c, err := scanCase(q.QueryRow(caseSelect+` WHERE c.id = ?`, caseID))
	if err != nil {
		return err
	}
	cadence, err := normalizeCadence(b.Cadence, b.IsPeriodic)
	if err != nil {
		return err
	}
	if err := checkCadenceChangeQ(q, c, cadence); err != nil {
		return err
	}
	// A person moving the internal deadline resets its anchor; an
	// untouched one keeps the day the series was set for.
	anchor := c.InternalDeadlineAnchorDay
	if b.InternalDeadline != c.InternalDeadline {
		anchor = dateAnchorDay(b.InternalDeadline)
	}
	internalTime := b.InternalDeadlineTime
	if b.InternalDeadline == "" || !model.ValidClock(internalTime) {
		internalTime = ""
	}
	links := boolInt(c.LinksAllowed)
	if b.LinksAllowed != nil {
		links = boolInt(*b.LinksAllowed)
	}
	handoff := c.FileHandoff
	if b.FileHandoff != "" {
		handoff = b.FileHandoff
	}
	if !model.ValidFileHandoff(handoff) {
		return errors.New("invalid file handoff")
	}
	if err := checkFileHandoffChangeQ(q, c, handoff); err != nil {
		return err
	}
	if c.SeriesID != 0 && cadence != c.EffectiveCadence() {
		if err := ensureSeriesWritableQ(q, c); err != nil {
			return err
		}
	}
	if _, err := q.Exec(`UPDATE cases SET title = ?, description = ?, basis = ?, doc_number = ?,
			sent_date = ?, internal_deadline = ?, internal_deadline_anchor_day = ?, owner_user_id = ?, approver_user_id = ?, response_method = ?,
			internal_deadline_time = ?, links_allowed = ?, file_handoff = ?, updated_at = ?
		WHERE id = ?`,
		b.Title, b.Description, b.Basis, b.DocNumber, sentDate, internalDeadline, anchor, owner, approver, b.ResponseMethod, internalTime, links, handoff, Now(), caseID); err != nil {
		return err
	}
	return applyCadence(q, c, cadence)
}

// CheckFileHandoffChange refuses stranding stored submission or
// final bytes. Exported so the edit handler can check before it
// applies question or recipient changes.
func (s *Store) CheckFileHandoffChange(c model.Case, handoff string) error {
	return checkFileHandoffChangeQ(s.db, c, handoff)
}
func checkFileHandoffChangeQ(q querier, c model.Case, handoff string) error {
	if handoff == "" {
		handoff = c.FileHandoff
	}
	if !model.ValidFileHandoff(handoff) {
		return errors.New("invalid file handoff")
	}
	if handoff != model.FileHandoffReference || c.FileHandoff == handoff {
		return nil
	}
	var n int
	if err := q.QueryRow(`SELECT
		(SELECT COUNT(*) FROM submission_files f JOIN submissions v ON v.id=f.submission_id
		 JOIN case_recipients r ON r.id=v.case_recipient_id
		 WHERE r.case_id=? AND f.storage_name<>'') +
		(SELECT COUNT(*) FROM final_submission_files f JOIN final_submissions v ON v.id=f.final_submission_id
		 WHERE v.case_id=? AND f.storage_name<>'')`, c.ID, c.ID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrStoredFileBytes
	}
	return nil
}

// StampSentDate sets the case's 発出日 to date when it is still
// empty. It is called when an outgoing case is issued (created as
// sent, or moved draft -> sent) without a hand-entered issue date.
func (s *Store) StampSentDate(caseID int64, date string) error {
	if err := s.ensureCaseWritable(caseID); err != nil {
		return err
	}
	_, err := s.db.Exec(`UPDATE cases SET sent_date = ?
		WHERE id = ? AND COALESCE(sent_date, '') = '' AND COALESCE(archived_at,'') = ''`, date, caseID)
	return err
}

// QuestionEdit is one row of the edit screen's question list: an
// existing question (ID > 0, updated in place so its answers stay
// attached) or a new one (ID == 0, inserted).
type QuestionEdit struct {
	ID       int64
	Question model.Question
}

// ReplaceQuestions replaces a case's question set with the edited
// list. Existing questions are updated by ID (position is re-set
// from the list order), new ones inserted, and ones missing from
// the list deleted — but a question is deleted only when it
// carries no answers at all (drafts included); otherwise
// ErrQuestionHasAnswers is returned and nothing changes.
func (s *Store) ReplaceQuestions(caseID int64, edits []QuestionEdit) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := replaceQuestionsQ(tx, caseID, edits); err != nil {
		return err
	}
	return tx.Commit()
}

func replaceQuestionsQ(tx querier, caseID int64, edits []QuestionEdit) error {
	if err := ensureCaseWritable(tx, caseID); err != nil {
		return err
	}
	existing, err := listQuestionsQ(tx, caseID)
	if err != nil {
		return err
	}
	have := map[int64]bool{}
	for _, old := range existing {
		have[old.ID] = true
	}
	keep := map[int64]bool{}
	for _, e := range edits {
		if e.ID > 0 {
			if !have[e.ID] || keep[e.ID] {
				return ErrStaleState
			}
			keep[e.ID] = true
		}
	}
	for _, old := range existing {
		if keep[old.ID] {
			continue
		}
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM answers WHERE question_id = ?`,
			old.ID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrQuestionHasAnswers
		}
	}
	for i, e := range edits {
		q := e.Question
		required := 0
		if q.Required {
			required = 1
		}
		if e.ID > 0 {
			if _, err := tx.Exec(`UPDATE questions SET position = ?, label = ?, type = ?, options = ?, required = ?,
					section = ?, help_text = ?, example = ?, unit = ?, decimal_places = ?, min_value = ?, max_value = ?
				WHERE id = ? AND case_id = ?`,
				i+1, q.Label, q.Type, q.Options, required,
				q.Section, q.HelpText, q.Example, q.Unit, q.DecimalPlaces, q.MinValue, q.MaxValue,
				e.ID, caseID); err != nil {
				return fmt.Errorf("update question: %w", err)
			}
		} else {
			if _, err := tx.Exec(`INSERT INTO questions (case_id, position, label, type, options, required,
					section, help_text, example, unit, decimal_places, min_value, max_value)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				caseID, i+1, q.Label, q.Type, q.Options, required,
				q.Section, q.HelpText, q.Example, q.Unit, q.DecimalPlaces, q.MinValue, q.MaxValue); err != nil {
				return fmt.Errorf("insert question: %w", err)
			}
		}
	}
	for _, old := range existing {
		if !keep[old.ID] {
			if _, err := tx.Exec(`DELETE FROM questions WHERE id = ?`, old.ID); err != nil {
				return fmt.Errorf("delete question: %w", err)
			}
		}
	}
	return nil
}

// ReplaceRecipients replaces a case's recipient organization set.
// Rows for organizations no longer listed are deleted, but only
// while they are still 未送付 (not_sent) — anything further along
// returns ErrRecipientLocked and nothing changes (recipients are
// editable only before 発出， R-06). New organizations are inserted
// as not_sent.
func (s *Store) ReplaceRecipients(caseID int64, orgIDs []int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := replaceRecipientsQ(tx, caseID, orgIDs); err != nil {
		return err
	}
	return tx.Commit()
}

func replaceRecipientsQ(tx querier, caseID int64, orgIDs []int64) error {
	if err := ensureCaseWritable(tx, caseID); err != nil {
		return err
	}
	caseRow, err := scanCase(tx.QueryRow(caseSelect+` WHERE c.id = ?`, caseID))
	if err != nil {
		return err
	}
	initial := model.RecipientSent
	if caseRow.Status == model.CaseDraft {
		initial = model.RecipientNotSent
	}
	current, err := listRecipientsQ(tx, caseID)
	if err != nil {
		return err
	}
	want := map[int64]bool{}
	for _, id := range orgIDs {
		want[id] = true
	}
	have := map[int64]bool{}
	for _, r := range current {
		have[r.OrgID] = true
		if !want[r.OrgID] && r.Status != model.RecipientNotSent {
			return ErrRecipientLocked
		}
	}
	for _, r := range current {
		if !want[r.OrgID] {
			if _, err := tx.Exec(`DELETE FROM case_recipients WHERE id = ?`, r.ID); err != nil {
				return fmt.Errorf("delete recipient: %w", err)
			}
		}
	}
	for _, orgID := range orgIDs {
		if !have[orgID] {
			if _, err := tx.Exec(`INSERT INTO case_recipients (case_id, org_id, status) VALUES (?, ?, ?)`,
				caseID, orgID, initial); err != nil {
				return fmt.Errorf("insert recipient: %w", err)
			}
		}
	}
	return nil
}

// --- Deadline changes (D-05) ------------------------------------------

// applyDeadlineChange performs a deadline change inside tx: it
// updates the case and appends the history row, returning the
// previous deadline. The reason is mandatory; callers validate it.
func applyDeadlineChange(tx *sql.Tx, caseID int64, newDeadline string, changedBy int64, reason, source string, extReqID int64) (string, error) {
	// Date-only path (extension approval): the stated time stays.
	var clock string
	if err := tx.QueryRow(`SELECT deadline_time FROM cases WHERE id = ?`, caseID).Scan(&clock); err != nil {
		return "", err
	}
	return applyDeadlineChangeTime(tx, caseID, newDeadline, clock, changedBy, reason, source, extReqID)
}

func applyDeadlineChangeTime(tx *sql.Tx, caseID int64, newDeadline, newTime string, changedBy int64, reason, source string, extReqID int64) (string, error) {
	var old, oldTime string
	if err := tx.QueryRow(`SELECT COALESCE(deadline, ''), deadline_time FROM cases WHERE id = ?`, caseID).Scan(&old, &oldTime); err != nil {
		return "", err
	}
	if newDeadline == "" || !model.ValidClock(newTime) {
		newTime = ""
	}
	var nd any
	if newDeadline != "" {
		nd = newDeadline
	}
	if _, err := tx.Exec(`UPDATE cases SET deadline = ?, deadline_time = ?, deadline_anchor_day = ?, updated_at = ? WHERE id = ?`,
		nd, newTime, dateAnchorDay(newDeadline), Now(), caseID); err != nil {
		return "", err
	}
	var changer, ext any
	if changedBy > 0 {
		changer = changedBy
	}
	if extReqID > 0 {
		ext = extReqID
	}
	if _, err := tx.Exec(`INSERT INTO deadline_changes
			(case_id, old_deadline, new_deadline, changed_by, reason, source, extension_request_id, old_deadline_time, new_deadline_time)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		caseID, old, newDeadline, changer, reason, source, ext, oldTime, newTime); err != nil {
		return "", err
	}
	return old, nil
}

// ChangeDeadline changes a case's answer deadline directly (the
// sending organization's own action), recording the reason and the
// before/after values (D-05).
func (s *Store) ChangeDeadline(caseID int64, newDeadline string, changedBy int64, reason string) (string, error) {
	c, err := s.GetCase(caseID)
	if err != nil {
		return "", err
	}
	return s.ChangeDeadlineWithTime(caseID, newDeadline, c.DeadlineTime, changedBy, reason)
}

// ChangeDeadlineWithTime is ChangeDeadline including the stated
// time; a time-only change is a real change with a history row.
func (s *Store) ChangeDeadlineWithTime(caseID int64, newDeadline, newTime string, changedBy int64, reason string) (string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := ensureCaseWritable(tx, caseID); err != nil {
		return "", err
	}
	var current, currentTime string
	if err := tx.QueryRow(`SELECT COALESCE(deadline, ''), deadline_time FROM cases WHERE id = ?`, caseID).Scan(&current, &currentTime); err != nil {
		return "", err
	}
	if newDeadline == "" || !model.ValidClock(newTime) {
		newTime = ""
	}
	if current == newDeadline && currentTime == newTime {
		return current, ErrDeadlineUnchanged
	}
	old, err := applyDeadlineChangeTime(tx, caseID, newDeadline, newTime, changedBy, reason, model.DeadlineChangeDirect, 0)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return old, nil
}

const deadlineChangeSelect = `
SELECT d.id, d.case_id, d.old_deadline, d.new_deadline, COALESCE(d.changed_by, 0),
       d.reason, d.source, COALESCE(d.extension_request_id, 0), d.created_at,
       COALESCE(u.name, ''), d.old_deadline_time, d.new_deadline_time
FROM deadline_changes d
LEFT JOIN users u ON u.id = d.changed_by`

// ListDeadlineChanges returns a case's deadline change history
// (D-05), oldest first.
func (s *Store) ListDeadlineChanges(caseID int64) ([]model.DeadlineChange, error) {
	rows, err := s.db.Query(deadlineChangeSelect+`
		WHERE d.case_id = ? ORDER BY d.id ASC`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.DeadlineChange
	for rows.Next() {
		var d model.DeadlineChange
		var created string
		if err := rows.Scan(&d.ID, &d.CaseID, &d.OldDeadline, &d.NewDeadline, &d.ChangedBy,
			&d.Reason, &d.Source, &d.ExtensionRequestID, &created, &d.ChangedByName, &d.OldDeadlineTime, &d.NewDeadlineTime); err != nil {
			return nil, err
		}
		d.CreatedAt = ParseTime(created)
		out = append(out, d)
	}
	return out, rows.Err()
}

// --- Extension requests （延長依頼， 3.2 / D-05) -------------------------

// CreateExtensionRequest records a recipient organization's request
// to extend the case's deadline. At most one undecided request may
// exist per assignment (ErrExtensionPending otherwise).
func (s *Store) CreateExtensionRequest(caseID, recipientID, requestedBy int64, requestedDeadline, reason string) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := ensureCaseWritable(tx, caseID); err != nil {
		return 0, err
	}
	var belongs int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM case_recipients WHERE id=? AND case_id=?`,
		recipientID, caseID).Scan(&belongs); err != nil {
		return 0, err
	}
	if belongs != 1 {
		return 0, ErrStaleState
	}
	var pending int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM extension_requests
		WHERE case_recipient_id = ? AND status = 'requested'`, recipientID).Scan(&pending); err != nil {
		return 0, err
	}
	if pending > 0 {
		return 0, ErrExtensionPending
	}
	var by any
	if requestedBy > 0 {
		by = requestedBy
	}
	// The partial unique index (0027) is the guarantee; the count
	// above, under the same write lock, is what turns it into the
	// named error instead of a constraint message.
	res, err := tx.Exec(`INSERT INTO extension_requests
			(case_id, case_recipient_id, requested_by, requested_deadline, reason)
		VALUES (?, ?, ?, ?, ?)`, caseID, recipientID, by, requestedDeadline, reason)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

const extensionRequestSelect = `
SELECT e.id, e.case_id, e.case_recipient_id, COALESCE(e.requested_by, 0),
       e.requested_deadline, e.reason, e.status, COALESCE(e.decided_by, 0),
       e.decision_note, COALESCE(e.decided_at, ''), e.created_at,
       COALESCE(NULLIF(o.path,''), o.name, ''), COALESCE(ru.name, ''), COALESCE(du.name, '')
FROM extension_requests e
LEFT JOIN case_recipients r ON r.id = e.case_recipient_id
LEFT JOIN organizations o ON o.id = r.org_id
LEFT JOIN users ru ON ru.id = e.requested_by
LEFT JOIN users du ON du.id = e.decided_by`

func scanExtensionRequest(row interface{ Scan(...any) error }) (model.ExtensionRequest, error) {
	var e model.ExtensionRequest
	var decidedAt, created string
	err := row.Scan(&e.ID, &e.CaseID, &e.CaseRecipientID, &e.RequestedBy,
		&e.RequestedDeadline, &e.Reason, &e.Status, &e.DecidedBy,
		&e.DecisionNote, &decidedAt, &created,
		&e.RecipientOrgName, &e.RequestedByName, &e.DecidedByName)
	e.DecidedAt = ParseTime(decidedAt)
	e.CreatedAt = ParseTime(created)
	return e, err
}

// GetExtensionRequest returns one extension request.
func (s *Store) GetExtensionRequest(id int64) (model.ExtensionRequest, error) {
	return scanExtensionRequest(s.db.QueryRow(extensionRequestSelect+` WHERE e.id = ?`, id))
}

// ListExtensionRequests returns a case's extension requests, newest
// first.
func (s *Store) ListExtensionRequests(caseID int64) ([]model.ExtensionRequest, error) {
	rows, err := s.db.Query(extensionRequestSelect+`
		WHERE e.case_id = ? ORDER BY e.id DESC`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.ExtensionRequest
	for rows.Next() {
		e, err := scanExtensionRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// DecideExtensionRequest records the sending organization's
// decision on a pending request. On approval, the case deadline is
// moved to the requested deadline through the same history
// mechanism as a direct change (source 'extension_request', reason
// = the request's reason plus the approval note when given), in
// the same transaction. A request that is no longer pending returns
// ErrExtensionDecided.
func (s *Store) DecideExtensionRequest(id int64, approve bool, decidedBy int64, note string) (model.ExtensionRequest, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return model.ExtensionRequest{}, err
	}
	defer tx.Rollback()
	if err := ensureRowCaseWritableQ(tx, `SELECT case_id FROM extension_requests WHERE id = ?`, id); err != nil {
		return model.ExtensionRequest{}, err
	}
	var req model.ExtensionRequest
	var decidedAt, created string
	err = tx.QueryRow(extensionRequestSelect+` WHERE e.id = ?`, id).Scan(
		&req.ID, &req.CaseID, &req.CaseRecipientID, &req.RequestedBy,
		&req.RequestedDeadline, &req.Reason, &req.Status, &req.DecidedBy,
		&req.DecisionNote, &decidedAt, &created,
		&req.RecipientOrgName, &req.RequestedByName, &req.DecidedByName)
	if err != nil {
		return model.ExtensionRequest{}, err
	}
	if req.Status != model.ExtensionRequested {
		return model.ExtensionRequest{}, ErrExtensionDecided
	}
	status := model.ExtensionRejected
	if approve {
		status = model.ExtensionApproved
	}
	var decider any
	if decidedBy > 0 {
		decider = decidedBy
	}
	res, err := tx.Exec(`UPDATE extension_requests
			SET status = ?, decided_by = ?, decision_note = ?, decided_at = ?
			WHERE id = ? AND status='requested'`, status, decider, note, Now(), id)
	if err != nil {
		return model.ExtensionRequest{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return model.ExtensionRequest{}, ErrExtensionDecided
	}
	if approve {
		var current string
		if err := tx.QueryRow(`SELECT COALESCE(deadline, '') FROM cases WHERE id = ?`,
			req.CaseID).Scan(&current); err != nil {
			return model.ExtensionRequest{}, err
		}
		if current != req.RequestedDeadline {
			reason := "延長依頼の承認（理由とメモは依頼記録にあります）"
			if _, err := applyDeadlineChange(tx, req.CaseID, req.RequestedDeadline,
				decidedBy, reason, model.DeadlineChangeExtensionRequest, id); err != nil {
				return model.ExtensionRequest{}, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return model.ExtensionRequest{}, err
	}
	return s.GetExtensionRequest(id)
}
