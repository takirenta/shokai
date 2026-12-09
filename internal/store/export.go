package store

import (
	"database/sql"

	"shokai/internal/model"
)

// This file holds the "list everything" queries used by the data
// export endpoints (internal/web/export.go). They mirror the
// per-case queries in queries.go but span the whole database, in a
// stable order so exports are reproducible.

// ListAllRecipients returns every recipient row of every case,
// ordered by case then recipient ID.
func (s *Store) ListAllRecipients() ([]model.Recipient, error) {
	rows, err := s.db.Query(recipientSelect + ` ORDER BY r.case_id, r.id`)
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
func (s *Store) ListAllQuestions() ([]model.Question, error) {
	rows, err := s.db.Query(`SELECT id, case_id, position, label, type, options, required
		FROM questions ORDER BY case_id, position`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Question
	for rows.Next() {
		var q model.Question
		var required int
		if err := rows.Scan(&q.ID, &q.CaseID, &q.Position, &q.Label, &q.Type, &q.Options, &required); err != nil {
			return nil, err
		}
		q.Required = required != 0
		out = append(out, q)
	}
	return out, rows.Err()
}

// ListAllAnswers returns every answer in the database, ordered by
// recipient then question. Draft values are included in the result;
// whether a draft may be exposed is the caller's decision — the
// full JSON export attaches a draft only when the exporting user
// belongs to the answering organization (Q-06, U-03).
func (s *Store) ListAllAnswers() ([]model.Answer, error) {
	rows, err := s.db.Query(`SELECT id, case_recipient_id, question_id, value, draft_value, updated_at
		FROM answers ORDER BY case_recipient_id, question_id`)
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

// ListAllComments returns every comment in the database, oldest
// first.
func (s *Store) ListAllComments() ([]model.Comment, error) {
	rows, err := s.db.Query(`
		SELECT c.id, c.case_id, COALESCE(c.author_user_id, 0), c.body, c.created_at,
		       COALESCE(u.name, '')
		FROM comments c
		LEFT JOIN users u ON u.id = c.author_user_id
		ORDER BY c.id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Comment
	for rows.Next() {
		var cm model.Comment
		var created string
		if err := rows.Scan(&cm.ID, &cm.CaseID, &cm.AuthorID, &cm.Body, &created, &cm.AuthorName); err != nil {
			return nil, err
		}
		cm.CreatedAt = ParseTime(created)
		out = append(out, cm)
	}
	return out, rows.Err()
}

// ListAllAuditEntries returns the whole audit log, oldest first.
func (s *Store) ListAllAuditEntries() ([]model.AuditEntry, error) {
	rows, err := s.db.Query(`
		SELECT a.id, COALESCE(a.actor_user_id, 0), a.action, a.entity_type, COALESCE(a.entity_id, 0),
		       a.detail, a.created_at, COALESCE(u.name, '')
		FROM audit_log a
		LEFT JOIN users u ON u.id = a.actor_user_id
		ORDER BY a.id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.AuditEntry
	for rows.Next() {
		var e model.AuditEntry
		var created string
		if err := rows.Scan(&e.ID, &e.ActorUserID, &e.Action, &e.EntityType, &e.EntityID,
			&e.Detail, &created, &e.ActorName); err != nil {
			return nil, err
		}
		e.CreatedAt = ParseTime(created)
		out = append(out, e)
	}
	return out, rows.Err()
}
