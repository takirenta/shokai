package store

import (
	"log"

	"shokai/internal/model"
)

// AuditRecord is one audit-log row a caller asks a write to carry.
// The audited write paths below insert it in the same transaction
// as the change it describes, so an audit failure rolls the change
// back instead of leaving a ledger event nobody can account for.
// Paths that still call Store.Audit after their write are listed in
// docs/architecture.md; comments deliberately have no audit row
// (the append-only comment row is itself the record).
type AuditRecord struct {
	ActorID    int64
	Action     string
	EntityType string
	EntityID   int64
	Detail     string
}

// writeAudit is the one audit INSERT, on the database or on a
// caller's transaction.
func (s *Store) writeAudit(q querier, a AuditRecord) error {
	var actor any
	if a.ActorID > 0 {
		actor = a.ActorID
	}
	_, err := q.Exec(`INSERT INTO audit_log (actor_user_id, action, entity_type, entity_id, detail, source_ip)
		VALUES (?, ?, ?, ?, ?, ?)`, actor, a.Action, a.EntityType, a.EntityID, a.Detail, s.sourceIP)
	if err != nil {
		log.Printf("ERROR audit log write failed action=%s entity=%s/%d: %v", a.Action, a.EntityType, a.EntityID, err)
	}
	return err
}

// CreateCaseAudited is CreateCase with its case.create audit row in
// the same transaction. Attachments the web layer adds afterwards
// stay their own writes (their failure is already reported as "the
// case exists, attach again").
func (s *Store) CreateCaseAudited(nc NewCase, actorID int64, detail string) (int64, error) {
	return s.createCase(nc, func(id int64) *AuditRecord {
		return &AuditRecord{ActorID: actorID, Action: "case.create", EntityType: "case", EntityID: id, Detail: detail}
	})
}

// CreateCaseAuditedOnce is CreateCaseAudited with the creation
// form's one-time token; created is false when this request is a
// repeat of one that already made the case.
func (s *Store) CreateCaseAuditedOnce(nc NewCase, actorID int64, detail, token string) (int64, bool, error) {
	return s.createCaseOnce(nc, func(id int64) *AuditRecord {
		return &AuditRecord{ActorID: actorID, Action: "case.create", EntityType: "case", EntityID: id, Detail: detail}
	}, actorID, token)
}

// CaseStatusChange is one web case-status transition: the guarded
// from-status, an optional reason, issuance (recipients flip with
// the case), an optional 発出日 stamp, and the audit detail the web
// layer composed (it knows the labels and unresolved rows).
type CaseStatusChange struct {
	CaseID        int64
	From          string
	Status        string
	Reason        string
	ActorID       int64
	Issue         bool   // outgoing issuance: not-sent recipients become sent
	StampSentDate string // "" = leave 発出日 alone; otherwise set it if empty
	Detail        string
}

// ChangeCaseStatusAudited applies the whole transition and its
// case.status audit row in one transaction, replacing the old
// issue / reason / stamp / audit sequence of separate writes.
func (s *Store) ChangeCaseStatusAudited(c CaseStatusChange) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := ensureCaseWritable(tx, c.CaseID); err != nil {
		return err
	}
	now := Now()
	var by any
	if c.ActorID > 0 {
		by = c.ActorID
	}
	reasoned := func(from string) error {
		res, err := tx.Exec(`UPDATE cases SET status=?,status_reason=?,status_set_by=?,status_set_at=?,updated_at=? WHERE id=? AND status=?`,
			c.Status, c.Reason, by, now, now, c.CaseID, from)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrStatusChanged
		}
		return nil
	}
	switch {
	case c.Issue:
		res, err := tx.Exec(`UPDATE cases SET status='sent',updated_at=? WHERE id=? AND status=?`, now, c.CaseID, c.From)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrStatusChanged
		}
		if _, err := tx.Exec(`UPDATE case_recipients SET status='sent',updated_at=? WHERE case_id=? AND status='not_sent'`, now, c.CaseID); err != nil {
			return err
		}
		if c.Reason != "" {
			if err := reasoned(model.CaseSent); err != nil {
				return err
			}
		}
	case c.Reason != "":
		if err := reasoned(c.From); err != nil {
			return err
		}
	default:
		res, err := tx.Exec(`UPDATE cases SET status=?,status_reason='',status_set_by=NULL,status_set_at=NULL,updated_at=? WHERE id=? AND status=?`,
			c.Status, now, c.CaseID, c.From)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrStatusChanged
		}
	}
	if c.StampSentDate != "" {
		if _, err := tx.Exec(`UPDATE cases SET sent_date=? WHERE id=? AND COALESCE(sent_date,'')=''`, c.StampSentDate, c.CaseID); err != nil {
			return err
		}
	}
	if err := s.writeAudit(tx, AuditRecord{ActorID: c.ActorID, Action: "case.status", EntityType: "case", EntityID: c.CaseID, Detail: c.Detail}); err != nil {
		return err
	}
	return tx.Commit()
}

// startIncomingCaseTx moves an incoming case still 未着手 to 作成中
// inside a submission's transaction. Conditional, so a status
// someone else changed meanwhile is never clobbered.
func startIncomingCaseTx(tx querier, recipientID int64) error {
	_, err := tx.Exec(`UPDATE cases SET status=?,status_reason='',status_set_by=NULL,status_set_at=NULL,updated_at=?
		WHERE direction=? AND status=? AND id=(SELECT case_id FROM case_recipients WHERE id=?)`,
		model.CaseInProgress, Now(), model.DirectionIncoming, model.CaseNotStarted, recipientID)
	return err
}

// SetRecipientStatusWithReasonAudited is SetRecipientStatusWithReason
// with its audit row in the same transaction. The web layer's
// follow-ups (a 差し戻し thread post, notifications) stay after it.
func (s *Store) SetRecipientStatusWithReasonAudited(recipientID int64, expected RecipientState, status, reason string, actorID int64, audit AuditRecord) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Case still open, and the row still exactly what the screen
	// showed — status and latest versions — read under the write
	// lock. The web check alone left a closed case or an unseen
	// version 2 completable.
	caseID, current, err := recipientStateQ(tx, recipientID)
	if err != nil {
		return err
	}
	if err := caseOpenQ(tx, caseID); err != nil {
		return err
	}
	if current != expected {
		return ErrStaleState
	}
	var by any
	if actorID > 0 {
		by = actorID
	}
	now := Now()
	res, err := tx.Exec(`UPDATE case_recipients
		SET status = ?, status_reason = ?, status_set_by = ?, status_set_at = ?, updated_at = ?
		WHERE id = ? AND status = ?`, status, reason, by, now, now, recipientID, expected.Status)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrStaleState
	}
	if err := s.writeAudit(tx, audit); err != nil {
		return err
	}
	return tx.Commit()
}
