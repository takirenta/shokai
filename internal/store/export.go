package store

import (
	"database/sql"
	"strings"

	"shokai/internal/model"
)

// This file holds the "list everything" queries used by the data
// export endpoints (internal/web/export.go). They mirror the
// per-case queries in queries.go but span the whole database, in a
// stable order so exports are reproducible.

func visibleScope(caseExpr string, viewer []int64) (string, []any) {
	if len(viewer) != 2 {
		return "1=1", nil
	}
	cond := strings.ReplaceAll(visibleCaseCondition, "c.", "vc.")
	return "EXISTS (SELECT 1 FROM cases vc WHERE vc.id=" + caseExpr + " AND " + cond + ")", []any{viewer[0], viewer[0], viewer[1]}
}

// ListAllRecipients returns every recipient row of every case,
// ordered by case then recipient ID.
func (s *Store) ListAllRecipients(viewer ...int64) ([]model.Recipient, error) {
	where, args := visibleScope("r.case_id", viewer)
	rows, err := s.db.Query(recipientSelect+` WHERE `+where+` ORDER BY r.case_id, r.id`, args...)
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

// ListAllQuestions returns every question of every case, ordered by
// case then position.
func (s *Store) ListAllQuestions(viewer ...int64) ([]model.Question, error) {
	where, args := visibleScope("questions.case_id", viewer)
	rows, err := s.db.Query(questionSelect+` WHERE `+where+` ORDER BY case_id, position`, args...)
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

// ListAllAnswers returns every answer in the database, ordered by
// recipient then question. Draft values are included in the result;
// whether a draft may be exposed is the caller's decision — the
// full JSON export attaches a draft only when the exporting user
// belongs to the answering organization (Q-06, U-03).
func (s *Store) ListAllAnswers(viewer ...int64) ([]model.Answer, error) {
	where, args := visibleScope("(SELECT case_id FROM case_recipients WHERE id=answers.case_recipient_id)", viewer)
	rows, err := s.db.Query(`SELECT id, case_recipient_id, question_id, value, draft_value, updated_at
		FROM answers WHERE `+where+` ORDER BY case_recipient_id, question_id`, args...)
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

// ListAllCaseComments returns every case-level comment in the
// database, oldest first. Recipient-specific Q&A thread posts are
// deliberately excluded: each thread is private to the sender and
// that one recipient organization (M-02), so it must not enter a
// full export merely because another organization can see the case.
func (s *Store) ListAllCaseComments(viewer ...int64) ([]model.Comment, error) {
	where, args := visibleScope("c.case_id", viewer)
	rows, err := s.db.Query(`
		SELECT c.id, c.case_id, COALESCE(c.author_user_id, 0), c.body, c.created_at,
		       COALESCE(u.name, ''), `+hidingSelect("c")+`
		FROM comments c
		LEFT JOIN users u ON u.id = c.author_user_id
		LEFT JOIN users hu ON hu.id = c.hidden_by
		WHERE c.case_recipient_id IS NULL AND `+where+`
		ORDER BY c.id ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Comment
	for rows.Next() {
		var cm model.Comment
		var created string
		var hs hidingScan
		if err := rows.Scan(&cm.ID, &cm.CaseID, &cm.AuthorID, &cm.Body, &created, &cm.AuthorName,
			&hs.hidden, &cm.HiddenBy, &cm.HiddenReasonCategory, &hs.purged, &cm.HiddenByName); err != nil {
			return nil, err
		}
		cm.CreatedAt = ParseTime(created)
		hs.apply(&cm.AccidentHiding)
		maskHiddenComment(&cm)
		out = append(out, cm)
	}
	return out, rows.Err()
}

// ListAllAuditEntries returns the whole audit log, oldest first.
func (s *Store) ListAllAuditEntries(viewer ...int64) ([]model.AuditEntry, error) {
	where, args := visibleScope("a.entity_id", viewer)
	if len(viewer) == 2 {
		where = "a.entity_type='case' AND " + where
	}
	rows, err := s.db.Query(auditSelect+` WHERE `+where+` ORDER BY a.id ASC`, args...)
	if err != nil {
		return nil, err
	}
	return scanAuditRows(rows)
}
