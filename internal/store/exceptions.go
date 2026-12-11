package store

import (
	"errors"
	"fmt"

	"shokai/internal/model"
)

// Exceptions (migration 0016): 該当なし・対象外 rows, 中止・無効 and
// reasoned closures, and recipients added after issuance. Who may
// do which of these, and from which status, is decided by the web
// layer (it knows the actor); the store keeps the record exact —
// status, reason, actor and time in one write, so a reason can
// never be attached to a status it does not explain.

// ErrRecipientExists is returned by AddRecipients when an
// organization is already a recipient of the case.
var ErrRecipientExists = errors.New("recipient already on the case")

// SetRecipientStatusWithReason changes a recipient's status and
// records the reason, actor and time with it. The reason may be ""
// only where the caller has established none is needed (completing
// a row that did submit); the actor and time are recorded either
// way.
func (s *Store) SetRecipientStatusWithReason(recipientID int64, status, reason string, actorID int64) error {
	if err := s.ensureRecipientWritable(recipientID); err != nil {
		return err
	}
	var by any
	if actorID > 0 {
		by = actorID
	}
	now := Now()
	_, err := s.db.Exec(`UPDATE case_recipients
		SET status = ?, status_reason = ?, status_set_by = ?, status_set_at = ?, updated_at = ?
		WHERE id = ?`, status, reason, by, now, now, recipientID)
	return err
}

// SetCaseStatusWithReason is SetRecipientStatusWithReason for a
// case: 中止・無効, or closing with rows still unresolved.
func (s *Store) SetCaseStatusWithReason(caseID int64, status, reason string, actorID int64) error {
	if err := s.ensureCaseWritable(caseID); err != nil {
		return err
	}
	var by any
	if actorID > 0 {
		by = actorID
	}
	now := Now()
	_, err := s.db.Exec(`UPDATE cases
		SET status = ?, status_reason = ?, status_set_by = ?, status_set_at = ?, updated_at = ?
		WHERE id = ? AND COALESCE(archived_at,'') = ''`, status, reason, by, now, now, caseID)
	return err
}

// RecipientHasResponse reports whether anything was actually
// submitted for a row: a submission version in a file case, or
// a non-empty submitted answer in a form case. A form draft is not
// a response — completing a row on the strength of an unsubmitted
// draft nobody else may even read would be a lie, so that closure
// needs a reason like any other empty one.
func (s *Store) RecipientHasResponse(recipientID int64) (bool, error) {
	return recipientHasResponse(s.db, recipientID)
}

// AddRecipients adds recipient rows to an issued case, in one
// transaction, and returns them. New rows start 送付済（未回答）:
// the case is already out, so they owe the same work as everyone
// else from the moment they are added — the caller has validated
// that the organizations are valid, active parties for the case
// kind, and notifies them. There is deliberately no matching
// remove: a row with history leaves through 対象外 with a reason,
// never by disappearing.
func (s *Store) AddRecipients(caseID int64, orgIDs []int64) ([]model.Recipient, error) {
	if len(orgIDs) == 0 {
		return nil, ErrInvalidCaseParties
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := ensureCaseWritable(tx, caseID); err != nil {
		return nil, err
	}
	if err := caseOpenQ(tx, caseID); err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	var ids []int64
	for _, orgID := range orgIDs {
		if seen[orgID] {
			return nil, ErrRecipientExists
		}
		seen[orgID] = true
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM case_recipients WHERE case_id = ? AND org_id = ?`,
			caseID, orgID).Scan(&n); err != nil {
			return nil, err
		}
		if n > 0 {
			return nil, ErrRecipientExists
		}
		res, err := tx.Exec(`INSERT INTO case_recipients (case_id, org_id, status) VALUES (?, ?, ?)`,
			caseID, orgID, model.RecipientSent)
		if err != nil {
			return nil, fmt.Errorf("insert recipient: %w", err)
		}
		id, _ := res.LastInsertId()
		ids = append(ids, id)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	out := make([]model.Recipient, 0, len(ids))
	for _, id := range ids {
		rec, err := s.GetRecipient(id)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

var ErrStatusChanged = errors.New("status changed")

func (s *Store) SetCaseStatusWithReasonFrom(caseID int64, from, status, reason string, actorID int64) error {
	if err := s.ensureCaseWritable(caseID); err != nil {
		return err
	}
	var by any
	if actorID > 0 {
		by = actorID
	}
	now := Now()
	res, err := s.db.Exec(`UPDATE cases SET status=?,status_reason=?,status_set_by=?,status_set_at=?,updated_at=? WHERE id=? AND status=? AND COALESCE(archived_at,'')=''`, status, reason, by, now, now, caseID, from)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return ErrStatusChanged
	}
	return nil
}
func (s *Store) UpdateCaseStatusFrom(caseID int64, from, status string) error {
	if err := s.ensureCaseWritable(caseID); err != nil {
		return err
	}
	res, err := s.db.Exec(`UPDATE cases SET status=?,status_reason='',status_set_by=NULL,status_set_at=NULL,updated_at=? WHERE id=? AND status=? AND COALESCE(archived_at,'')=''`, status, Now(), caseID, from)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return ErrStatusChanged
	}
	return nil
}
