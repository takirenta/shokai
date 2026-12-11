package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"shokai/internal/model"
)

// --- Organizations & users ---------------------------------------------

func (s *Store) ListUsers() ([]model.User, error) {
	rows, err := s.db.Query(`SELECT id, org_id, name, email, role, created_at FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.User
	for rows.Next() {
		var u model.User
		var created string
		if err := rows.Scan(&u.ID, &u.OrgID, &u.Name, &u.Email, &u.Role, &created); err != nil {
			return nil, err
		}
		u.CreatedAt = ParseTime(created)
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) GetUser(id int64) (model.User, error) {
	var u model.User
	var created string
	err := s.db.QueryRow(`SELECT id, org_id, name, email, role, created_at FROM users WHERE id = ?`, id).
		Scan(&u.ID, &u.OrgID, &u.Name, &u.Email, &u.Role, &created)
	u.CreatedAt = ParseTime(created)
	return u, err
}

// --- Cases ---------------------------------------------------------------

const caseSelect = `
SELECT c.id, c.direction, c.kind, COALESCE(c.owner_org_id,0), c.title, c.description, c.sender_org_id,
       COALESCE(c.owner_user_id, 0), COALESCE(c.deadline, ''), COALESCE(c.internal_deadline,''), c.status,
       c.created_at, c.updated_at,
       COALESCE(NULLIF(o.path,''), o.name, ''), COALESCE(o.kind,''), COALESCE(NULLIF(oo.path,''), oo.name, ''), COALESCE(u.name, ''),
       (SELECT COUNT(*) FROM case_recipients r WHERE r.case_id = c.id),
       (SELECT COUNT(*) FROM case_recipients r WHERE r.case_id = c.id AND r.status IN ('answered', 'reviewing', 'done')),
       c.basis, c.doc_number, COALESCE(c.sent_date, ''),
       COALESCE(c.approver_user_id, 0), COALESCE(au.name, ''),
       COALESCE(c.previous_case_id, 0), COALESCE(c.series_id, 0), c.is_periodic, c.response_method, c.cadence, c.deadline_anchor_day, c.internal_deadline_anchor_day,
       (SELECT COUNT(*) FROM case_recipients r WHERE r.case_id = c.id AND r.status IN ('not_sent', 'sent', 'drafting')),
       (SELECT COUNT(*) FROM case_recipients r WHERE r.case_id = c.id AND r.status = 'answered'),
       (SELECT COUNT(*) FROM case_recipients r WHERE r.case_id = c.id AND r.status = 'reviewing'),
       (SELECT COUNT(*) FROM case_recipients r WHERE r.case_id = c.id AND r.status = 'returned'),
       (SELECT COUNT(*) FROM case_recipients r WHERE r.case_id = c.id AND r.status = 'done'),
       (SELECT COUNT(*) FROM case_recipients r WHERE r.case_id = c.id AND r.status = 'not_applicable'),
       (SELECT COUNT(*) FROM case_recipients r WHERE r.case_id = c.id AND r.status = 'excluded'),
       c.status_reason, COALESCE(c.status_set_by, 0), COALESCE(su.name, ''), COALESCE(c.status_set_at, ''),
       c.deadline_time, c.internal_deadline_time, c.links_allowed, c.file_handoff,
       COALESCE(c.retention_review_date,''), c.hold_kind, c.hold_reason, COALESCE(c.hold_placed_by,0), COALESCE(hou.name,''), COALESCE(c.hold_placed_at,''),
       COALESCE(c.archived_at,''), COALESCE(c.archived_by,0), COALESCE(aru.name,'')
FROM cases c
LEFT JOIN organizations o ON o.id = c.sender_org_id
LEFT JOIN organizations oo ON oo.id = c.owner_org_id
LEFT JOIN users u ON u.id = c.owner_user_id
LEFT JOIN users au ON au.id = c.approver_user_id
LEFT JOIN users su ON su.id = c.status_set_by
LEFT JOIN users hou ON hou.id = c.hold_placed_by
LEFT JOIN users aru ON aru.id = c.archived_by`

func scanCase(row interface{ Scan(...any) error }) (model.Case, error) {
	var c model.Case
	var created, updated, statusSetAt, holdPlacedAt, archivedAt string
	var periodic, links int
	err := row.Scan(&c.ID, &c.Direction, &c.Kind, &c.OwnerOrgID, &c.Title, &c.Description, &c.SenderOrgID,
		&c.OwnerUserID, &c.Deadline, &c.InternalDeadline, &c.Status, &created, &updated,
		&c.SenderOrgName, &c.SenderOrgKind, &c.OwnerOrgName, &c.OwnerName, &c.RecipientTotal, &c.RecipientDone,
		&c.Basis, &c.DocNumber, &c.SentDate, &c.ApproverUserID, &c.ApproverName,
		&c.PreviousCaseID, &c.SeriesID, &periodic, &c.ResponseMethod, &c.Cadence, &c.DeadlineAnchorDay, &c.InternalDeadlineAnchorDay,
		&c.ProgressUnsubmitted, &c.ProgressSubmitted, &c.ProgressReviewing, &c.ProgressReturned, &c.ProgressCompleted,
		&c.ProgressNotApplicable, &c.ProgressExcluded, &c.StatusReason, &c.StatusSetBy, &c.StatusSetByName, &statusSetAt,
		&c.DeadlineTime, &c.InternalDeadlineTime, &links, &c.FileHandoff,
		&c.RetentionReviewDate, &c.HoldKind, &c.HoldReason, &c.HoldPlacedBy, &c.HoldPlacedByName, &holdPlacedAt,
		&archivedAt, &c.ArchivedBy, &c.ArchivedByName)
	c.IsPeriodic = periodic != 0
	c.LinksAllowed = links != 0
	c.CreatedAt = ParseTime(created)
	c.UpdatedAt = ParseTime(updated)
	c.StatusSetAt = ParseTime(statusSetAt)
	c.HoldPlacedAt = ParseTime(holdPlacedAt)
	c.ArchivedAt = ParseTime(archivedAt)
	return c, err
}

// ListCases returns the cases visible to the user (U-03 plus
// watcher access, C-09 — see visibility.go), newest first,
// archived cases included: its callers are the full exports, and
// archiving must never make a case unexportable. Daily work goes
// through the case-list filter, which excludes archived by default.
// direction "" means both.
func (s *Store) ListCases(direction string, orgID, userID int64) ([]model.Case, error) {
	q := caseSelect + ` WHERE ` + visibleCaseCondition
	args := []any{orgID, orgID, userID}
	if direction != "" {
		q += ` AND c.direction = ?`
		args = append(args, direction)
	}
	q += ` ORDER BY c.id DESC`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Case
	for rows.Next() {
		c, err := scanCase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetCase returns a case without any visibility check. It is for
// internal use only; user-facing paths must use GetCaseVisible
// (visibility.go) so U-03 is enforced.
func (s *Store) GetCase(id int64) (model.Case, error) {
	return scanCase(s.db.QueryRow(caseSelect+` WHERE c.id = ?`, id))
}

// NewCase carries everything needed to create a case in one call.
type NewCase struct {
	Direction            string
	Kind                 string
	OwnerOrgID           int64
	Title                string
	Description          string
	SenderOrgID          int64
	OwnerUserID          int64
	Deadline             string
	InternalDeadline     string
	DeadlineTime         string
	InternalDeadlineTime string
	// LinksAllowed is retired compatibility only (0024). A legacy
	// internal caller that states false and no FileHandoff meant
	// uploaded files, so normalizeNewCase reads it as upload.
	LinksAllowed *bool
	// FileHandoff "" = reference, the ordinary new case.
	FileHandoff  string
	Status       string
	Questions    []model.Question
	RecipientOrg []int64 // organization IDs to address the case to

	// C-02 fields. SentDate is the issue date （発出日）: for an
	// incoming case it is the sender's issue date as printed on
	// the inquiry document; for an outgoing case created already
	// issued, the caller stamps the issue date (today when not
	// specified by hand).
	Basis          string
	DocNumber      string
	SentDate       string
	ApproverUserID int64

	PreviousCaseID int64
	SeriesID       int64
	IsPeriodic     bool // legacy flag: true with no Cadence means annual
	Cadence        string
	// Anchor days carried from the previous edition; 0 derives
	// them from the dates themselves.
	DeadlineAnchorDay         int
	InternalDeadlineAnchorDay int
	ResponseMethod            string
}

// CreateCase inserts a case with its questions and recipient rows in
// one transaction and returns the new case ID.
func (s *Store) CreateCase(nc NewCase) (int64, error) { return s.createCase(nc, nil) }

func (s *Store) createCase(nc NewCase, audit func(int64) *AuditRecord) (int64, error) {
	id, _, err := s.createCaseOnce(nc, audit, 0, "")
	return id, err
}

// createCaseOnce is createCase with an optional one-time creation
// token (0027). The token row and the case commit together, so a
// double click or a retried POST — even one that queued on the write
// lock while the first request ran — finds the first case instead
// of making a second. created says which request this was, so the
// caller does not attach the files or send the notices twice.
func (s *Store) createCaseOnce(nc NewCase, audit func(int64) *AuditRecord, actorID int64, token string) (int64, bool, error) {
	nc, err := normalizeNewCase(nc)
	if err != nil {
		return 0, false, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	hash := ""
	if token != "" && actorID > 0 {
		sum := sha256.Sum256([]byte(token))
		hash = hex.EncodeToString(sum[:])
		var existing int64
		err := tx.QueryRow(`SELECT case_id FROM case_creation_requests WHERE user_id=? AND token_hash=?`,
			actorID, hash).Scan(&existing)
		if err == nil {
			return existing, false, tx.Commit()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
		// Request bookkeeping, not history: a form left open for a
		// month is not a retry anybody is still making.
		if _, err := tx.Exec(`DELETE FROM case_creation_requests WHERE created_at < ?`,
			time.Now().UTC().AddDate(0, 0, -30).Format(time.RFC3339)); err != nil {
			return 0, false, err
		}
	}
	id, err := insertCaseQ(tx, nc)
	if err != nil {
		return 0, false, err
	}
	if audit != nil {
		if err := s.writeAudit(tx, *audit(id)); err != nil {
			return 0, false, err
		}
	}
	if hash != "" {
		if _, err := tx.Exec(`INSERT INTO case_creation_requests (user_id, token_hash, case_id) VALUES (?,?,?)`,
			actorID, hash, id); err != nil {
			return 0, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return id, true, nil
}

func normalizeNewCase(nc NewCase) (NewCase, error) {
	if nc.Kind == "" {
		if nc.Direction == model.DirectionIncoming {
			nc.Kind = model.CaseKindExternalIncoming
		} else {
			nc.Kind = model.CaseKindInternal
		}
	}
	// Creation-only gate: every store creation path (CreateCase,
	// CreateCaseAudited, bulk apply, next edition; duplication goes
	// through CreateCase) normalizes here before insertCaseQ, so no
	// path can mint a legacy external-outgoing case. Existing rows
	// are untouched — nothing here runs on read or edit.
	if nc.Kind == model.CaseKindExternalOutgoing {
		return nc, ErrLegacyExternalOutgoing
	}
	if nc.Direction == "" {
		nc.Direction = model.DirectionForKind(nc.Kind)
	}
	if nc.ResponseMethod == "" {
		// New cases use existing file formats by default. The questions fallback
		// keeps older internal callers that supplied a form definition
		// without naming the method working as form cases.
		nc.ResponseMethod = model.ResponseFile
		if len(nc.Questions) > 0 {
			nc.ResponseMethod = model.ResponseForm
		}
	}
	if nc.ResponseMethod == model.ResponseFile {
		nc.Questions = nil
	}
	if nc.FileHandoff == "" {
		nc.FileHandoff = model.FileHandoffReference
		if nc.LinksAllowed != nil && !*nc.LinksAllowed {
			nc.FileHandoff = model.FileHandoffUpload
		}
	}
	if !model.ValidFileHandoff(nc.FileHandoff) {
		return nc, fmt.Errorf("invalid file handoff %q", nc.FileHandoff)
	}
	// A time without its date is not a deadline.
	if nc.Deadline == "" || !model.ValidClock(nc.DeadlineTime) {
		nc.DeadlineTime = ""
	}
	if nc.InternalDeadline == "" || !model.ValidClock(nc.InternalDeadlineTime) {
		nc.InternalDeadlineTime = ""
	}
	if nc.OwnerOrgID == 0 {
		nc.OwnerOrgID = nc.SenderOrgID
	}
	cadence, err := normalizeCadence(nc.Cadence, nc.IsPeriodic)
	if err != nil {
		return nc, err
	}
	nc.Cadence = cadence
	if nc.DeadlineAnchorDay == 0 {
		nc.DeadlineAnchorDay = dateAnchorDay(nc.Deadline)
	}
	if nc.InternalDeadlineAnchorDay == 0 {
		nc.InternalDeadlineAnchorDay = dateAnchorDay(nc.InternalDeadline)
	}
	return nc, nil
}

// insertCaseQ inserts a normalized case with its questions and
// recipient rows. Split out so next-edition creation can add
// assignees, watchers and template rows in the same transaction.
func insertCaseQ(tx querier, nc NewCase) (int64, error) {
	var owner any
	if nc.OwnerUserID > 0 {
		owner = nc.OwnerUserID
	}
	var deadline any
	if nc.Deadline != "" {
		deadline = nc.Deadline
	}
	var internalDeadline any
	if nc.InternalDeadline != "" {
		internalDeadline = nc.InternalDeadline
	}
	var sentDate any
	if nc.SentDate != "" {
		sentDate = nc.SentDate
	}
	var approver any
	if nc.ApproverUserID > 0 {
		approver = nc.ApproverUserID
	}
	var previous, series any
	if nc.PreviousCaseID > 0 {
		previous = nc.PreviousCaseID
	}
	if nc.SeriesID > 0 {
		series = nc.SeriesID
	}
	periodic := 0
	if nc.Cadence != "" {
		periodic = 1
	}
	links := 1
	if nc.LinksAllowed != nil && !*nc.LinksAllowed {
		links = 0
	}
	res, err := tx.Exec(`INSERT INTO cases (direction, kind, owner_org_id, title, description, sender_org_id, owner_user_id, deadline, internal_deadline, status,
			basis, doc_number, sent_date, approver_user_id, previous_case_id, series_id, is_periodic, response_method, cadence, deadline_anchor_day, internal_deadline_anchor_day,
			deadline_time, internal_deadline_time, links_allowed, file_handoff)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		nc.Direction, nc.Kind, nc.OwnerOrgID, nc.Title, nc.Description, nc.SenderOrgID, owner, deadline, internalDeadline, nc.Status,
		nc.Basis, nc.DocNumber, sentDate, approver, previous, series, periodic, nc.ResponseMethod, nc.Cadence, nc.DeadlineAnchorDay, nc.InternalDeadlineAnchorDay,
		nc.DeadlineTime, nc.InternalDeadlineTime, links, nc.FileHandoff)
	if err != nil {
		return 0, fmt.Errorf("insert case: %w", err)
	}
	caseID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	for i, q := range nc.Questions {
		required := 0
		if q.Required {
			required = 1
		}
		var prevQ any
		if q.PreviousQuestionID > 0 {
			prevQ = q.PreviousQuestionID
		}
		if _, err := tx.Exec(`INSERT INTO questions (case_id, position, label, type, options, required,
				section, help_text, example, unit, decimal_places, min_value, max_value, previous_question_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			caseID, i+1, q.Label, q.Type, q.Options, required,
			q.Section, q.HelpText, q.Example, q.Unit, q.DecimalPlaces, q.MinValue, q.MaxValue, prevQ); err != nil {
			return 0, fmt.Errorf("insert question: %w", err)
		}
	}
	initial := model.RecipientSent
	if nc.Status == model.CaseDraft {
		initial = model.RecipientNotSent
	}
	for _, orgID := range nc.RecipientOrg {
		if _, err := tx.Exec(`INSERT INTO case_recipients (case_id, org_id, status) VALUES (?, ?, ?)`,
			caseID, orgID, initial); err != nil {
			return 0, fmt.Errorf("insert recipient: %w", err)
		}
	}
	return caseID, nil
}

// UpdateCaseStatus changes a case's status and touches updated_at.
// It is the reason-less path (automatic moves, ordinary workflow),
// so it clears the reason recorded with the previous status — a
// stale 中止 or closure reason must never sit on a status it does
// not explain. Reasoned transitions go through
// SetCaseStatusWithReason (exceptions.go).
func (s *Store) UpdateCaseStatus(caseID int64, status string) error {
	if err := s.ensureCaseWritable(caseID); err != nil {
		return err
	}
	_, err := s.db.Exec(`UPDATE cases SET status = ?, status_reason = '', status_set_by = NULL, status_set_at = NULL, updated_at = ? WHERE id = ? AND COALESCE(archived_at,'') = ''`, status, Now(), caseID)
	return err
}

// --- Recipients ------------------------------------------------------------

const recipientSelect = `
SELECT r.id, r.case_id, r.org_id, COALESCE(r.assigned_user_id, 0), r.status,
       COALESCE(r.responded_at, ''), r.created_at, r.updated_at,
       COALESCE(NULLIF(o.path,''), o.name, ''), COALESCE(o.kind,''), COALESCE(o.active,1), COALESCE(u.name, ''),
       r.status_reason, COALESCE(r.status_set_by, 0), COALESCE(rsu.name, ''), COALESCE(r.status_set_at, ''),
       r.deadline_override, r.deadline_override_time, r.deadline_override_reason,
       COALESCE(r.deadline_override_set_by, 0), COALESCE(dou.name, ''), COALESCE(r.deadline_override_set_at, '')
FROM case_recipients r
LEFT JOIN organizations o ON o.id = r.org_id
LEFT JOIN users u ON u.id = r.assigned_user_id
LEFT JOIN users rsu ON rsu.id = r.status_set_by
LEFT JOIN users dou ON dou.id = r.deadline_override_set_by`

func scanRecipient(row interface{ Scan(...any) error }) (model.Recipient, error) {
	var r model.Recipient
	var created, updated, statusSetAt, overrideAt string
	var active int
	err := row.Scan(&r.ID, &r.CaseID, &r.OrgID, &r.AssignedUserID, &r.Status,
		&r.RespondedAt, &created, &updated, &r.OrgName, &r.OrgKind, &active, &r.AssignedUserName,
		&r.StatusReason, &r.StatusSetBy, &r.StatusSetByName, &statusSetAt,
		&r.DeadlineOverride, &r.DeadlineOverrideTime, &r.DeadlineOverrideReason,
		&r.DeadlineOverrideSetBy, &r.DeadlineOverrideByName, &overrideAt)
	r.DeadlineOverrideSetAt = ParseTime(overrideAt)
	r.OrgActive = active != 0
	r.CreatedAt = ParseTime(created)
	r.UpdatedAt = ParseTime(updated)
	r.StatusSetAt = ParseTime(statusSetAt)
	return r, err
}

func (s *Store) ListRecipients(caseID int64) ([]model.Recipient, error) {
	return listRecipientsQ(s.db, caseID)
}

func listRecipientsQ(q querier, caseID int64) ([]model.Recipient, error) {
	rows, err := q.Query(recipientSelect+` WHERE r.case_id = ? ORDER BY r.id`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Recipient
	for rows.Next() {
		r, err := scanRecipient(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetRecipient(id int64) (model.Recipient, error) {
	return scanRecipient(s.db.QueryRow(recipientSelect+` WHERE r.id = ?`, id))
}

// UpdateRecipientStatus changes a recipient's status. When the new
// status is "answered", responded_at is stamped. Like
// UpdateCaseStatus it is the reason-less path and clears the reason
// recorded with the previous status; reasoned transitions go
// through SetRecipientStatusWithReason (exceptions.go).
func (s *Store) UpdateRecipientStatus(recipientID int64, status string) error {
	if err := s.ensureRecipientWritable(recipientID); err != nil {
		return err
	}
	if status == model.RecipientAnswered {
		_, err := s.db.Exec(`UPDATE case_recipients SET status = ?, responded_at = ?, status_reason = '', status_set_by = NULL, status_set_at = NULL, updated_at = ? WHERE id = ?`,
			status, Now(), Now(), recipientID)
		return err
	}
	_, err := s.db.Exec(`UPDATE case_recipients SET status = ?, status_reason = '', status_set_by = NULL, status_set_at = NULL, updated_at = ? WHERE id = ?`,
		status, Now(), recipientID)
	return err
}

// --- Questions & answers ---------------------------------------------------

// questionSelect lists every question column, including the
// Q-02/Q-03 definition settings (migration 0011).
const questionSelect = `
SELECT id, case_id, position, label, type, options, required,
       section, help_text, example, unit, decimal_places, min_value, max_value,
       COALESCE(previous_question_id, 0)
FROM questions`

func scanQuestion(row interface{ Scan(...any) error }) (model.Question, error) {
	var q model.Question
	var required int
	err := row.Scan(&q.ID, &q.CaseID, &q.Position, &q.Label, &q.Type, &q.Options, &required,
		&q.Section, &q.HelpText, &q.Example, &q.Unit, &q.DecimalPlaces, &q.MinValue, &q.MaxValue, &q.PreviousQuestionID)
	q.Required = required != 0
	return q, err
}

func (s *Store) ListQuestions(caseID int64) ([]model.Question, error) {
	return listQuestionsQ(s.db, caseID)
}

func listQuestionsQ(q querier, caseID int64) ([]model.Question, error) {
	rows, err := q.Query(questionSelect+` WHERE case_id = ? ORDER BY position`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Question
	for rows.Next() {
		q, err := scanQuestion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// AnswerRowsByRecipient returns the full answer rows of one
// recipient, including draft values. Draft values are the answering
// organization's private working data (Q-06, U-03): callers must
// only expose them to users of that same organization. The answer
// screens are the intended caller (they are restricted to the
// recipient's own organization by the handler).
func (s *Store) AnswerRowsByRecipient(recipientID int64) ([]model.Answer, error) {
	rows, err := s.db.Query(`SELECT id, case_recipient_id, question_id, value, draft_value, updated_at
		FROM answers WHERE case_recipient_id = ? ORDER BY question_id`, recipientID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Answer
	for rows.Next() {
		var a model.Answer
		var draft sql.NullString
		var updated string
		if err := rows.Scan(&a.ID, &a.CaseRecipientID, &a.QuestionID, &a.Value, &draft, &updated); err != nil {
			return nil, err
		}
		a.DraftValue = draft.String
		a.HasDraft = draft.Valid
		a.UpdatedAt = ParseTime(updated)
		out = append(out, a)
	}
	return out, rows.Err()
}

// SaveAnswers upserts a recipient's submitted values directly, in
// one transaction. It bypasses the draft flow and is used by the
// seed data; the web answer flow goes through SaveDraftAnswers /
// SubmitAnswers instead.
func (s *Store) SaveAnswers(recipientID int64, values map[int64]string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := ensureRecipientWritableQ(tx, recipientID); err != nil {
		return err
	}
	for qid, v := range values {
		if _, err := tx.Exec(`INSERT INTO answers (case_recipient_id, question_id, value, updated_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT (case_recipient_id, question_id)
			DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			recipientID, qid, v, Now()); err != nil {
			return fmt.Errorf("save answer: %w", err)
		}
	}
	return tx.Commit()
}

// SaveDraftAnswers upserts a recipient's draft values in one
// transaction. Submitted values are left untouched: until the
// recipient submits, the rest of the world keeps seeing the
// previously submitted values (or nothing).
func (s *Store) SaveDraftAnswers(recipientID int64, values map[int64]string) error {
	return s.SaveDraftAnswersGuarded(recipientID, values, "", false, nil)
}

// SaveDraftAnswersGuarded is the web draft save: the row must still
// be editable and, when token is set, still exactly the state the
// screen showed (AnswerToken) — both read inside the transaction,
// so a colleague's draft is a conflict, not a lost update. The
// status move is conditional in the same transaction (only a sent
// or returned row becomes 作成中; a submitted row stays submitted),
// an incoming case leaves 未着手, and the audit row rides along.
func (s *Store) SaveDraftAnswersGuarded(recipientID int64, values map[int64]string, token string, proxy bool, audit *AuditRecord) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := recipientEditableQ(tx, recipientID, proxy); err != nil {
		return err
	}
	if token != "" {
		if err := checkAnswerTokenQ(tx, recipientID, token); err != nil {
			return err
		}
	}
	for qid, v := range values {
		if _, err := tx.Exec(`INSERT INTO answers (case_recipient_id, question_id, value, draft_value, updated_at)
			VALUES (?, ?, '', ?, ?)
			ON CONFLICT (case_recipient_id, question_id)
			DO UPDATE SET draft_value = excluded.draft_value, updated_at = excluded.updated_at`,
			recipientID, qid, v, Now()); err != nil {
			return fmt.Errorf("save draft answer: %w", err)
		}
	}
	if _, err := tx.Exec(`UPDATE case_recipients SET status=?,status_reason='',status_set_by=NULL,status_set_at=NULL,updated_at=?
		WHERE id=? AND status IN (?,?)`, model.RecipientDrafting, Now(), recipientID,
		model.RecipientSent, model.RecipientReturned); err != nil {
		return err
	}
	if err := startIncomingCaseTx(tx, recipientID); err != nil {
		return err
	}
	if audit != nil {
		if err := s.writeAudit(tx, *audit); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SubmitAnswers fixes a form version with no named actor (seed and
// tests). The web flow calls SubmitFormAnswers with the actor, proxy
// facts and correction reason (records.go).
func (s *Store) SubmitAnswers(recipientID int64, values map[int64]string) error {
	_, err := s.SubmitFormAnswers(recipientID, values, FormSubmissionMeta{})
	return err
}

// CaseDraftAnswers returns the pending drafts of a case as
// recipient ID -> question ID -> draft value. Drafts are private to
// the answering organization (Q-06, U-03); this exists for the JSON
// exports, which attach a draft only to the export of the owning
// organization itself.
func (s *Store) CaseDraftAnswers(caseID int64) (map[int64]map[int64]string, error) {
	rows, err := s.db.Query(`
		SELECT a.case_recipient_id, a.question_id, a.draft_value
		FROM answers a
		JOIN case_recipients r ON r.id = a.case_recipient_id
		WHERE r.case_id = ? AND a.draft_value IS NOT NULL
		ORDER BY a.case_recipient_id, a.question_id`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]map[int64]string{}
	for rows.Next() {
		var rid, qid int64
		var v string
		if err := rows.Scan(&rid, &qid, &v); err != nil {
			return nil, err
		}
		if out[rid] == nil {
			out[rid] = map[int64]string{}
		}
		out[rid][qid] = v
	}
	return out, rows.Err()
}

// CaseAnswers returns every submitted answer of a case, for the
// aggregation view. Draft values are never selected here, so the
// aggregation (and everything built on it, like the answers CSV)
// only ever reflects formally submitted answers — a recipient with
// only drafts counts as unanswered.
func (s *Store) CaseAnswers(caseID int64) ([]model.Answer, error) {
	rows, err := s.db.Query(`
		SELECT a.id, a.case_recipient_id, a.question_id, a.value, a.updated_at
		FROM answers a
		JOIN case_recipients r ON r.id = a.case_recipient_id
		WHERE r.case_id = ?
		ORDER BY a.case_recipient_id, a.question_id`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Answer
	for rows.Next() {
		var a model.Answer
		var updated string
		if err := rows.Scan(&a.ID, &a.CaseRecipientID, &a.QuestionID, &a.Value, &updated); err != nil {
			return nil, err
		}
		a.UpdatedAt = ParseTime(updated)
		out = append(out, a)
	}
	return out, rows.Err()
}

// --- Audit log ---------------------------------------------------------------

// Audit records one audit-log entry on its own. actorID 0 = system.
// Important writes prefer the audited paths (audit.go), which put
// this row in the write's own transaction.
func (s *Store) Audit(actorID int64, action, entityType string, entityID int64, detail string) error {
	return s.writeAudit(s.db, AuditRecord{actorID, action, entityType, entityID, detail})
}

const auditSelect = `
	SELECT a.id, COALESCE(a.actor_user_id, 0), a.action, a.entity_type, COALESCE(a.entity_id, 0),
	       a.detail, a.created_at, COALESCE(u.name, ''), a.source_ip
	FROM audit_log a
	LEFT JOIN users u ON u.id = a.actor_user_id`

func scanAuditRows(rows *sql.Rows) ([]model.AuditEntry, error) {
	defer rows.Close()
	var out []model.AuditEntry
	for rows.Next() {
		var e model.AuditEntry
		var created string
		if err := rows.Scan(&e.ID, &e.ActorUserID, &e.Action, &e.EntityType, &e.EntityID,
			&e.Detail, &created, &e.ActorName, &e.SourceIP); err != nil {
			return nil, err
		}
		e.CreatedAt = ParseTime(created)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) ListAudit(limit int) ([]model.AuditEntry, error) {
	rows, err := s.db.Query(auditSelect+` ORDER BY a.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	return scanAuditRows(rows)
}

// ListAuditForCase returns the audit entries recorded against one
// case, oldest first — the case's activity history.
func (s *Store) ListAuditForCase(caseID int64) ([]model.AuditEntry, error) {
	rows, err := s.db.Query(auditSelect+`
		WHERE a.entity_type = 'case' AND a.entity_id = ?
		ORDER BY a.id ASC`, caseID)
	if err != nil {
		return nil, err
	}
	return scanAuditRows(rows)
}

// --- Comments ------------------------------------------------------------------
//
// Two scopes share the comments table (migration 0006):
//   * case-level comments (M-01): case_recipient_id IS NULL.
//   * assignment Q&A thread posts (M-02): case_recipient_id points
//     at the one recipient assignment the 疑義照会 is with.
// Comments are append-only (M-03): no update/delete functions exist
// on purpose.

// AddComment inserts a case-level comment on a case and returns its
// ID.
func (s *Store) AddComment(caseID, authorID int64, body string) (int64, error) {
	return s.addCaseComment(caseID, authorID, body, model.CommentPlain)
}

// AddNotice inserts a common notice (migration 0019): a case-level
// comment marked as the consolidating unit speaking to everyone.
// There is no recipient parameter on purpose — a notice is never a
// Q&A post, and a Q&A post is never a notice.
func (s *Store) AddNotice(caseID, authorID int64, body string) (int64, error) {
	return s.addCaseComment(caseID, authorID, body, model.CommentNotice)
}

func (s *Store) addCaseComment(caseID, authorID int64, body, kind string) (int64, error) {
	if err := s.ensureCaseWritable(caseID); err != nil {
		return 0, err
	}
	var author any
	if authorID > 0 {
		author = authorID
	}
	res, err := s.db.Exec(`INSERT INTO comments (case_id, author_user_id, body, kind) VALUES (?, ?, ?, ?)`,
		caseID, author, body, kind)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// AddAssignmentComment inserts a post into the Q&A thread of one
// recipient assignment (M-02) and returns its ID.
func (s *Store) AddAssignmentComment(caseID, recipientID, authorID int64, body string) (int64, error) {
	if err := s.ensureCaseWritable(caseID); err != nil {
		return 0, err
	}
	var author any
	if authorID > 0 {
		author = authorID
	}
	res, err := s.db.Exec(`INSERT INTO comments (case_id, case_recipient_id, author_user_id, body)
		VALUES (?, ?, ?, ?)`, caseID, recipientID, author, body)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

var commentSelect = `
SELECT c.id, c.case_id, COALESCE(c.case_recipient_id, 0), COALESCE(c.author_user_id, 0),
       c.body, c.created_at, c.kind, COALESCE(u.name, ''), COALESCE(NULLIF(o.path,''), o.name, ''), ` + hidingSelect("c") + `
FROM comments c
LEFT JOIN users u ON u.id = c.author_user_id
LEFT JOIN users hu ON hu.id = c.hidden_by
LEFT JOIN case_recipients r ON r.id = c.case_recipient_id
LEFT JOIN organizations o ON o.id = r.org_id`

func scanComments(rows *sql.Rows) ([]model.Comment, error) {
	var out []model.Comment
	for rows.Next() {
		var cm model.Comment
		var created string
		var hs hidingScan
		if err := rows.Scan(&cm.ID, &cm.CaseID, &cm.RecipientID, &cm.AuthorID,
			&cm.Body, &created, &cm.Kind, &cm.AuthorName, &cm.RecipientOrgName,
			&hs.hidden, &cm.HiddenBy, &cm.HiddenReasonCategory, &hs.purged, &cm.HiddenByName); err != nil {
			return nil, err
		}
		cm.CreatedAt = ParseTime(created)
		hs.apply(&cm.AccidentHiding)
		maskHiddenComment(&cm) // accident hiding: tombstone only (accident.go)
		out = append(out, cm)
	}
	return out, rows.Err()
}

// ListComments returns a case's case-level comments (M-01), oldest
// first. Assignment thread posts are NOT included; use
// ListAssignmentComments / ListThreadCommentsFor. (The case package
// export builds on this and therefore carries case-level comments
// only — thread posts are private to the two organizations of the
// assignment and must not leak into other organizations' exports.)
func (s *Store) ListComments(caseID int64) ([]model.Comment, error) {
	rows, err := s.db.Query(commentSelect+`
		WHERE c.case_id = ? AND c.case_recipient_id IS NULL
		ORDER BY c.id ASC`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanComments(rows)
}

// ListAssignmentComments returns the Q&A thread posts of one
// recipient assignment (M-02), oldest first. Callers must enforce
// the thread visibility rule before calling: only the sender
// organization and that recipient organization may read a thread.
func (s *Store) ListAssignmentComments(caseID, recipientID int64) ([]model.Comment, error) {
	rows, err := s.db.Query(commentSelect+`
		WHERE c.case_id = ? AND c.case_recipient_id = ?
		ORDER BY c.id ASC`, caseID, recipientID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanComments(rows)
}

// ListThreadCommentsFor returns every assignment-thread post of a
// case that a user of orgID is allowed to see: the threads of the
// assignments addressed to orgID, plus — when orgID is the case's
// sender organization — the threads of all assignments. This is
// the M-02 visibility rule: a thread is visible only to the sender
// organization and that one recipient organization. Watchers who
// belong to a third organization get nothing here, even though
// they can see the case itself (C-09 grants them case-level
// comments only).
func (s *Store) ListThreadCommentsFor(caseID, orgID int64) ([]model.Comment, error) {
	rows, err := s.db.Query(commentSelect+`
		JOIN cases cs ON cs.id = c.case_id
		WHERE c.case_id = ? AND c.case_recipient_id IS NOT NULL
		  AND ((r.org_id = ? OR cs.owner_org_id = ?) AND cs.kind <> 'external_outgoing')
		ORDER BY c.id ASC`, caseID, orgID, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanComments(rows)
}

// ErrNotFound is returned by getters when the row does not exist.
var ErrNotFound = sql.ErrNoRows
