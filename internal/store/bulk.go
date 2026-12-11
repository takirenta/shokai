package store

import (
	"errors"
	"fmt"

	"shokai/internal/model"
)

// Bulk recipient work and the unfinished-unit notification set
// (migration 0019 round; bulk itself needs no schema).
//
// Authority and eligibility are decided by the web layer, which
// knows the actor and owns the one transition table
// (recipientTransitionProblem) — bulk must not grow a second, laxer
// copy of the exception rules. What the store guarantees is the
// transaction: every row is re-read inside it, and if the case has
// closed, a row has moved, or a submission has arrived or vanished
// since the caller checked, nothing is written at all. A bulk
// action that half-applied would leave the ledger saying something
// nobody chose; all-or-nothing with one audit row per recipient is
// the whole design. There is no bulk 差し戻し・該当なし・対象外・再開:
// those carry a per-unit judgement and reason, and a checkbox
// column is how they would stop being judgements.

// ErrBulkConflict: a row (or the case) changed since eligibility
// was checked, or a selected row is not eligible after all. The
// caller reports it and the user reloads; nothing was written.
var ErrBulkConflict = errors.New("bulk target changed or ineligible")

// ErrNoBulkTargets: an all-missing reminder found nobody missing
// at POST time. Recording zero reminders as success would lie.
var ErrNoBulkTargets = errors.New("no eligible recipients")

func caseOpenInTx(q querier, caseID int64) error {
	var status string
	if err := q.QueryRow(`SELECT status FROM cases WHERE id = ?`, caseID).Scan(&status); err != nil {
		return ErrBulkConflict
	}
	switch status {
	case model.CaseDraft, model.CaseClosed, model.CaseAnswered, model.CaseCancelled:
		return ErrBulkConflict
	}
	return nil
}

func recipientHasResponse(q querier, recipientID int64) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT
		(SELECT COUNT(*) FROM submissions WHERE case_recipient_id = ?) +
		(SELECT COUNT(*) FROM answers WHERE case_recipient_id = ? AND value <> '')`,
		recipientID, recipientID).Scan(&n)
	return n > 0, err
}

// recipientResponsesQ is recipientHasResponse for every row of a
// case at once: the detail page's bulk lists and a 180-unit bulk
// completion asked it row by row, some hundreds of statements
// where two indexed ones answer (load test).
func recipientResponsesQ(q querier, caseID int64) (map[int64]bool, error) {
	out := map[int64]bool{}
	for _, query := range []string{
		`SELECT r.id FROM case_recipients r WHERE r.case_id = ?
		 AND EXISTS (SELECT 1 FROM submissions s WHERE s.case_recipient_id = r.id)`,
		`SELECT r.id FROM case_recipients r WHERE r.case_id = ?
		 AND EXISTS (SELECT 1 FROM answers a WHERE a.case_recipient_id = r.id AND a.value <> '')`,
	} {
		rows, err := q.Query(query, caseID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// CaseRecipientResponses returns which of a case's recipient rows
// have anything submitted, by recipient ID (RecipientHasResponse
// for the whole case).
func (s *Store) CaseRecipientResponses(caseID int64) (map[int64]bool, error) {
	return recipientResponsesQ(s.db, caseID)
}

// BulkTransition is one checked recipient move: the row as the
// caller read it, whether anything was submitted for it, the reason
// to store on this row (already narrowed by the caller — a
// no-submission completion reason is not stamped on rows that did
// submit), and this row's own audit detail.
type BulkTransition struct {
	Recipient   model.Recipient
	State       RecipientState // status and latest versions the screen showed
	Reason      string
	AuditDetail string
}

// ApplyBulkRecipientStatus moves every transition to status in one
// transaction, one audit row per recipient. Each row must still be
// exactly the state the screen showed (status and latest versions),
// on this case; otherwise ErrBulkConflict and no writes.
func (s *Store) ApplyBulkRecipientStatus(caseID int64, status string, actorID int64, rows []BulkTransition) error {
	if len(rows) == 0 {
		return ErrNoBulkTargets
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := ensureCaseWritable(tx, caseID); err != nil {
		return err
	}
	if err := caseOpenInTx(tx, caseID); err != nil {
		return err
	}
	// Re-read the whole case inside the transaction, not a row at a
	// time: the write lock is held throughout, and on a deadline
	// afternoon every other submission queues behind it. The state
	// carries the latest submission and form versions, so a version
	// nobody on this screen saw refuses the whole action.
	current, err := recipientStatesQ(tx, caseID)
	if err != nil {
		return err
	}
	seen := map[int64]bool{}
	for _, row := range rows {
		if seen[row.Recipient.ID] {
			return ErrBulkConflict
		}
		seen[row.Recipient.ID] = true
		if st, ok := current[row.Recipient.ID]; !ok || st != row.State {
			return ErrBulkConflict
		}
	}
	now := Now()
	for _, row := range rows {
		res, err := tx.Exec(`UPDATE case_recipients
			SET status = ?, status_reason = ?, status_set_by = ?, status_set_at = ?, updated_at = ?
			WHERE id = ? AND status = ?`, status, row.Reason, actorID, now, now, row.Recipient.ID, row.State.Status)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrBulkConflict
		}
		if err := s.importAudit(tx, actorID, "recipient.status", "case", caseID, row.AuditDetail); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// remindableInSQL mirrors the web layer's remindableStatus:
// sent / drafting / returned owe work; answered and reviewing are
// the consolidating unit's own phase, resolved rows owe nothing.
const remindableInSQL = `r.status IN ('sent','drafting','returned')`

// RecordReminders records one reminder per selected recipient — or,
// when ids is nil, per internal recipient who is missing right now,
// recomputed inside the transaction (the copy-ready reminder text may
// be minutes old, and a unit that submitted meanwhile must not be
// recorded as chased). The nil form belongs only to that internal
// generated text, so it never sweeps in an external legacy row —
// even from a stale screen or direct POST. Explicitly selected rows
// may still include such a row when contact really happened by an
// existing route. Selected rows that are not remindable, not on the case, or
// duplicated refuse the whole action. One reminder row and one audit
// row per recipient; nothing is sent, here or anywhere.
func (s *Store) RecordReminders(caseID int64, ids []int64, actorID int64, method, note string) ([]model.Recipient, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := ensureCaseWritable(tx, caseID); err != nil {
		return nil, err
	}
	if err := caseOpenInTx(tx, caseID); err != nil {
		return nil, err
	}
	var targets []model.Recipient
	if ids == nil {
		rows, err := tx.Query(recipientSelect+` WHERE r.case_id = ? AND o.kind = 'internal' AND `+remindableInSQL+` ORDER BY r.id`, caseID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			rec, err := scanRecipient(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			targets = append(targets, rec)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(targets) == 0 {
			return nil, ErrNoBulkTargets
		}
	} else {
		if len(ids) == 0 {
			return nil, ErrNoBulkTargets
		}
		seen := map[int64]bool{}
		for _, id := range ids {
			if seen[id] {
				return nil, ErrBulkConflict
			}
			seen[id] = true
			rec, err := scanRecipient(tx.QueryRow(recipientSelect+
				` WHERE r.id = ? AND r.case_id = ? AND `+remindableInSQL, id, caseID))
			if err != nil {
				return nil, ErrBulkConflict
			}
			targets = append(targets, rec)
		}
	}
	now := Now()
	for _, rec := range targets {
		if _, err := tx.Exec(`INSERT INTO reminders (assignment_id, reminded_by, reminded_at, method, note)
			VALUES (?, ?, ?, ?, ?)`, rec.ID, actorID, now, method, note); err != nil {
			return nil, err
		}
		detail := fmt.Sprintf("%s に催促（%s）", rec.OrgName, model.ReminderMethodLabel(method))
		if note != "" {
			detail += "：" + note
		}
		if err := s.importAudit(tx, actorID, "recipient.remind", "case", caseID, detail); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return targets, nil
}

// UnfinishedRecipientNotificationIDs resolves who hears about a
// common notice or a template change: for each internal recipient
// unit that still owes or is awaiting something (sent, drafting,
// answered, reviewing, returned — never done, 該当なし, 対象外,
// not-yet-sent, or an external organization, which has no login),
// the row's assignee when they are still a valid worker of that
// unit, otherwise the unit's workers (OrgWorkerIDs' definition).
// Assignee-first is the five-year lesson — the waiting list is the
// record and notifications go mainly to the person named — while
// the fallback keeps an unassigned or stale-assignee row reachable.
// A deactivated unit's row is not dropped: it still owes the work
// until somebody marks it 対象外. Watchers are the caller's to add.
func (s *Store) UnfinishedRecipientNotificationIDs(caseID int64) ([]int64, error) {
	recs, err := s.ListRecipients(caseID)
	if err != nil {
		return nil, err
	}
	var out []int64
	for _, rec := range recs {
		if rec.OrgKind != model.OrgKindInternal {
			continue
		}
		switch rec.Status {
		case model.RecipientSent, model.RecipientDrafting, model.RecipientAnswered,
			model.RecipientReviewing, model.RecipientReturned:
		default:
			continue
		}
		if rec.AssignedUserID > 0 {
			var n int
			err := s.db.QueryRow(`SELECT COUNT(*) FROM users
				WHERE id = ? AND org_id = ? AND disabled = 0
				  AND role IN ('admin','staff','sender','responder','member')`,
				rec.AssignedUserID, rec.OrgID).Scan(&n)
			if err == nil && n > 0 {
				out = append(out, rec.AssignedUserID)
				continue
			}
		}
		workers, err := s.OrgWorkerIDs(rec.OrgID)
		if err != nil {
			return nil, err
		}
		out = append(out, workers...)
	}
	return out, nil
}
