package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"shokai/internal/model"
)

// Retention review, hold and archive (migration 0026).
//
// The whole design is deliberately smaller than a records-management
// system: one explicit review date a person typed (never derived
// from a policy table Shokai does not know), at most one active
// legal/administrative hold with a required reason, and an annual
// list of what is due. Archiving takes a finished case out of daily
// work — the case list's default, board, dashboard, reminders,
// calendar, handover and periodic prompts — and makes it read-only,
// while an explicit archived filter still finds it by every ordinary
// keyword. There is no physical case deletion anywhere in the web
// UI, and archiving deletes nothing: the ledger, references, hashes
// and history stay, and the full exports keep carrying the case.
//
// Authority is the consolidating unit's own staff/admin, re-checked
// here against the user row (enabled, working role, that unit), so
// no caller can widen it: a recipient unit, a watcher, a viewer and
// a system administrator of another unit are all refused — an
// administrator is not an implicit case reader (visibility.go), and
// retention is case work, not account administration.
//
// Every transition writes its audit row in the same transaction.
// A hold's reason is in the raw audit row (so releasing the hold
// does not erase why it existed) and in the active columns; the web
// layer masks hold audit detail for common audiences and prints the
// active reason only to the consolidating unit.
//
// Read-only, and its exceptions. Archived content writes are refused
// in the web layer for every case POST route and again in the store
// mutators (ensureCaseWritable). Still allowed, on purpose:
//   - unarchiving, and placing/releasing a hold (a legal need can
//     arise years later);
//   - duplicating the case, which reads the source and writes only
//     a new draft;
//   - accident hiding of a sensitive mistake, and reassigning a
//     case whose consolidating unit has no active staff left —
//     account/accident administration that must not strand a case
//     (an administrator removing a transferred user's watcher
//     registrations likewise).
// Not allowed: the next edition, because creating one rewrites the
// source's series/cadence; unarchive first. A hold blocks archiving
// and purge-hidden for that case, nothing else.

var (
	ErrCaseArchived       = errors.New("case is archived and read-only")
	ErrCaseNotArchived    = errors.New("case is not archived")
	ErrCaseHeld           = errors.New("case has an active hold")
	ErrCaseNotHeld        = errors.New("case has no active hold")
	ErrCaseNotTerminal    = errors.New("only a finished case can be archived")
	ErrInvalidRetention   = errors.New("invalid retention date, hold kind or reason")
	ErrRetentionAuthority = errors.New("only staff of the consolidating unit may manage retention")
	ErrInvalidArchiveYear = errors.New("invalid archive year")
)

// ensureCaseWritable is the store side of archived read-only. A
// nonexistent case is left to the caller's own not-found handling.
func ensureCaseWritable(q querier, caseID int64) error {
	var archived sql.NullString
	err := q.QueryRow(`SELECT archived_at FROM cases WHERE id = ?`, caseID).Scan(&archived)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if archived.Valid && archived.String != "" {
		return ErrCaseArchived
	}
	return nil
}

func (s *Store) ensureCaseWritable(caseID int64) error {
	return ensureCaseWritable(s.db, caseID)
}

// ensureRecipientWritable / ensureAttachmentWritable /
// ensureExtensionWritable resolve the row's case first. A missing
// row is again the caller's own error to make.
func (s *Store) ensureRowCaseWritable(query string, id int64) error {
	return ensureRowCaseWritableQ(s.db, query, id)
}

func ensureRowCaseWritableQ(q querier, query string, id int64) error {
	var caseID int64
	err := q.QueryRow(query, id).Scan(&caseID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return ensureCaseWritable(q, caseID)
}

func ensureRecipientWritableQ(q querier, recipientID int64) error {
	var caseID int64
	err := q.QueryRow(`SELECT case_id FROM case_recipients WHERE id = ?`, recipientID).Scan(&caseID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return ensureCaseWritable(q, caseID)
}

func (s *Store) ensureRecipientWritable(recipientID int64) error {
	return s.ensureRowCaseWritable(`SELECT case_id FROM case_recipients WHERE id = ?`, recipientID)
}

func (s *Store) ensureAttachmentWritable(attachmentID int64) error {
	return s.ensureRowCaseWritable(`SELECT case_id FROM attachments WHERE id = ?`, attachmentID)
}

func (s *Store) ensureExtensionWritable(extensionID int64) error {
	return s.ensureRowCaseWritable(`SELECT case_id FROM extension_requests WHERE id = ?`, extensionID)
}

// ensureSeriesWritable refuses a write that would rewrite a whole
// series (cadence, edition linking) when any edition of it is
// archived: the archived edition must not change, and quietly
// leaving it on the old cadence would make the series lie.
func (s *Store) ensureSeriesWritable(c model.Case) error { return ensureSeriesWritableQ(s.db, c) }

func ensureSeriesWritableQ(q querier, c model.Case) error {
	if err := ensureCaseWritable(q, c.ID); err != nil {
		return err
	}
	if c.SeriesID == 0 {
		return nil
	}
	var n int
	if err := q.QueryRow(`SELECT COUNT(*) FROM cases WHERE series_id = ? AND archived_at IS NOT NULL`,
		c.SeriesID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrCaseArchived
	}
	return nil
}

// retentionTx loads the case and re-checks the actor inside one
// transaction, then runs fn; fn writes the transition and its audit
// row, and the two commit or roll back together.
func (s *Store) retentionTx(actorID, caseID int64, fn func(tx *sql.Tx, c model.Case) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	c, err := scanCase(tx.QueryRow(caseSelect+` WHERE c.id = ?`, caseID))
	if err != nil {
		return err
	}
	unit := c.OwnerOrgID
	if unit == 0 {
		unit = c.SenderOrgID
	}
	if _, err := eligibleWorker(tx, actorID, unit); err != nil {
		if errors.Is(err, ErrInvalidPerson) {
			return ErrRetentionAuthority
		}
		return err
	}
	if err := fn(tx, c); err != nil {
		return err
	}
	return tx.Commit()
}

// SetRetentionReviewDate sets or clears ("") the explicit review
// date. An archived case's date is frozen with the rest of it;
// unarchive to change it.
func (s *Store) SetRetentionReviewDate(actorID, caseID int64, date string) error {
	date = strings.TrimSpace(date)
	if date != "" {
		if _, err := time.Parse("2006-01-02", date); err != nil {
			return ErrInvalidRetention
		}
	}
	return s.retentionTx(actorID, caseID, func(tx *sql.Tx, c model.Case) error {
		if c.IsArchived() {
			return ErrCaseArchived
		}
		if c.RetentionReviewDate == date {
			return nil
		}
		var value any
		if date != "" {
			value = date
		}
		if _, err := tx.Exec(`UPDATE cases SET retention_review_date = ? WHERE id = ?`, value, caseID); err != nil {
			return err
		}
		detail := "保持見直し日を取り消しました"
		if date != "" {
			detail = fmt.Sprintf("保持見直し日を %s に設定しました", date)
		}
		return s.auditTx(tx, actorID, "case.retention_review", "case", caseID, detail)
	})
}

// PlaceCaseHold sets the one active hold. Allowed on an archived
// case; a second hold is refused rather than overwriting the first
// reason.
func (s *Store) PlaceCaseHold(actorID, caseID int64, kind, reason string) error {
	reason = strings.TrimSpace(reason)
	if (kind != model.HoldLegal && kind != model.HoldAdministrative) ||
		reason == "" || utf8.RuneCountInString(reason) > 1000 {
		return ErrInvalidRetention
	}
	return s.retentionTx(actorID, caseID, func(tx *sql.Tx, c model.Case) error {
		if c.HasHold() {
			return ErrCaseHeld
		}
		if _, err := tx.Exec(`UPDATE cases SET hold_kind = ?, hold_reason = ?,
			hold_placed_by = ?, hold_placed_at = ? WHERE id = ?`,
			kind, reason, actorID, Now(), caseID); err != nil {
			return err
		}
		return s.auditTx(tx, actorID, "case.hold_place", "case", caseID,
			fmt.Sprintf("%sを設定しました。理由：%s", model.HoldKindLabel(kind), reason))
	})
}

// ReleaseCaseHold clears the active hold. The audit row keeps the
// kind and reason it had.
func (s *Store) ReleaseCaseHold(actorID, caseID int64) error {
	return s.retentionTx(actorID, caseID, func(tx *sql.Tx, c model.Case) error {
		if !c.HasHold() {
			return ErrCaseNotHeld
		}
		if _, err := tx.Exec(`UPDATE cases SET hold_kind = '', hold_reason = '',
			hold_placed_by = NULL, hold_placed_at = NULL WHERE id = ?`, caseID); err != nil {
			return err
		}
		return s.auditTx(tx, actorID, "case.hold_release", "case", caseID,
			fmt.Sprintf("%sを解除しました。設定時の理由：%s", c.HoldLabel(), c.HoldReason))
	})
}

// ArchiveCase archives one finished, unheld case. No review date is
// required — the date drives the annual candidate list, it is not a
// permission slip — and nothing is deleted.
func (s *Store) ArchiveCase(actorID, caseID int64) error {
	return s.retentionTx(actorID, caseID, func(tx *sql.Tx, c model.Case) error {
		if c.IsArchived() {
			return ErrCaseArchived
		}
		if c.HasHold() {
			return ErrCaseHeld
		}
		if !c.IsTerminal() {
			return ErrCaseNotTerminal
		}
		if _, err := tx.Exec(`UPDATE cases SET archived_at = ?, archived_by = ? WHERE id = ?`,
			Now(), actorID, caseID); err != nil {
			return err
		}
		return s.auditTx(tx, actorID, "case.archive", "case", caseID,
			"案件をアーカイブしました（読み取り専用。削除はしていません）")
	})
}

// UnarchiveCase returns a case to daily work, exactly as it was.
// A hold on it stays on it.
func (s *Store) UnarchiveCase(actorID, caseID int64) error {
	return s.retentionTx(actorID, caseID, func(tx *sql.Tx, c model.Case) error {
		if !c.IsArchived() {
			return ErrCaseNotArchived
		}
		if _, err := tx.Exec(`UPDATE cases SET archived_at = NULL, archived_by = NULL WHERE id = ?`, caseID); err != nil {
			return err
		}
		return s.auditTx(tx, actorID, "case.unarchive", "case", caseID, "アーカイブを解除しました")
	})
}

func validArchiveYear(year int) bool { return year >= 2000 && year <= 2100 }

// ListArchiveCandidates is one unit's annual list: its own finished,
// unarchived, unheld cases whose explicit review date falls on or
// before the end of year — earlier years' leftovers included, so a
// missed year does not hide a case forever. A case with no review
// date is never guessed into the list, and a held case is never in
// it. Own unit only, by construction.
func (s *Store) ListArchiveCandidates(orgID int64, year int) ([]model.Case, error) {
	if !validArchiveYear(year) {
		return nil, ErrInvalidArchiveYear
	}
	return s.queryCases(caseSelect+`
		WHERE `+ownerOrgExpr+` = ? AND c.archived_at IS NULL AND c.hold_kind = ''
		  AND c.status IN `+terminalCaseStatuses+`
		  AND c.retention_review_date IS NOT NULL AND c.retention_review_date <= ?
		ORDER BY c.retention_review_date, c.id`, orgID, fmt.Sprintf("%04d-12-31", year))
}

// ListArchivedCases returns one unit's cases archived in year
// (Japanese wall time; stored stamps are UTC), for the annual
// archive package. The year is when the case was archived, not its
// deadline or review date, so every archived case belongs to
// exactly one package.
func (s *Store) ListArchivedCases(orgID int64, year int) ([]model.Case, error) {
	if !validArchiveYear(year) {
		return nil, ErrInvalidArchiveYear
	}
	return s.queryCases(caseSelect+`
		WHERE `+ownerOrgExpr+` = ? AND c.archived_at IS NOT NULL
		  AND substr(datetime(c.archived_at, '+9 hours'), 1, 4) = ?
		ORDER BY c.archived_at, c.id`, orgID, fmt.Sprintf("%04d", year))
}
