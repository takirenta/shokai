package store

import (
	"fmt"

	"shokai/internal/model"
)

// Reminders （催促， requirements D-03). A reminder is a record of a
// chasing action by the sending organization against one recipient
// assignment: when, by whom, by what method, with an optional note.
// Phase 1 sends nothing — the record is what the system keeps, and
// the recipient organization sees the count and latest date on the
// case page.

// ReminderStat aggregates the reminders issued for one recipient
// assignment.
type ReminderStat struct {
	Count  int
	LastAt string // raw stored timestamp of the most recent reminder
}

// AddReminder records one reminder against a recipient assignment
// and returns the new reminder ID.
func (s *Store) AddReminder(assignmentID, remindedBy int64, method, note string) (int64, error) {
	if err := s.ensureRecipientWritable(assignmentID); err != nil {
		return 0, err
	}
	var by any
	if remindedBy > 0 {
		by = remindedBy
	}
	res, err := s.db.Exec(`INSERT INTO reminders (assignment_id, reminded_by, reminded_at, method, note)
		VALUES (?, ?, ?, ?, ?)`, assignmentID, by, Now(), method, note)
	if err != nil {
		return 0, fmt.Errorf("insert reminder: %w", err)
	}
	return res.LastInsertId()
}

// RecipientReminderStats returns the reminder count and most
// recent reminder timestamp per recipient assignment of a case.
func (s *Store) RecipientReminderStats(caseID int64) (map[int64]ReminderStat, error) {
	rows, err := s.db.Query(`
		SELECT m.assignment_id, COUNT(*), MAX(m.reminded_at)
		FROM reminders m
		JOIN case_recipients r ON r.id = m.assignment_id
		WHERE r.case_id = ?
		GROUP BY m.assignment_id`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]ReminderStat{}
	for rows.Next() {
		var id int64
		var st ReminderStat
		if err := rows.Scan(&id, &st.Count, &st.LastAt); err != nil {
			return nil, err
		}
		out[id] = st
	}
	return out, rows.Err()
}

// ListReminderTargets returns the chasing worklist for one sending
// organization: recipients of its sent outgoing cases that have not
// completed (sent / drafting / returned — see the web layer's
// remindable rule) and whose case deadline is on or before
// untilDate. Callers pass untilDate = today + threshold days, so
// the list holds overdue and near-deadline items; overdue is a
// derived display computed from the deadline, never a status
// (D-02). Ordered by deadline, oldest first.
func (s *Store) ListReminderTargets(orgID int64, untilDate string) ([]model.ReminderTarget, error) {
	rows, err := s.db.Query(`
		SELECT c.id, c.title, COALESCE(c.previous_case_id, 0), COALESCE(c.series_id, 0), c.is_periodic, (CASE WHEN r.deadline_override<>'' THEN r.deadline_override ELSE (CASE WHEN c.kind='external_incoming' AND COALESCE(c.internal_deadline,'')<>'' THEN c.internal_deadline ELSE COALESCE(c.deadline,'') END) END), (CASE WHEN r.deadline_override<>'' THEN r.deadline_override_time WHEN c.kind='external_incoming' AND COALESCE(c.internal_deadline,'')<>'' THEN c.internal_deadline_time ELSE c.deadline_time END), c.kind,
		       r.id, r.case_id, r.org_id, COALESCE(r.assigned_user_id, 0), r.status,
		       COALESCE(r.responded_at, ''), r.created_at, r.updated_at,
		       COALESCE(NULLIF(o.path,''),o.name,''), COALESCE(o.kind,''), COALESCE(o.active,1), COALESCE(u.name, ''),
		       (SELECT COUNT(*) FROM reminders m WHERE m.assignment_id = r.id),
		       COALESCE((SELECT MAX(m2.reminded_at) FROM reminders m2 WHERE m2.assignment_id = r.id), '')
		FROM cases c
		JOIN case_recipients r ON r.case_id = c.id
		LEFT JOIN organizations o ON o.id = r.org_id
		LEFT JOIN users u ON u.id = r.assigned_user_id
		WHERE c.archived_at IS NULL AND c.owner_org_id = ? AND c.status NOT IN ('draft','closed','answered','cancelled')
		  AND r.status IN ('sent', 'drafting', 'returned')
		  AND (CASE WHEN r.deadline_override<>'' THEN r.deadline_override ELSE (CASE WHEN c.kind='external_incoming' AND COALESCE(c.internal_deadline,'')<>'' THEN c.internal_deadline ELSE COALESCE(c.deadline,'') END) END) != '' AND (CASE WHEN r.deadline_override<>'' THEN r.deadline_override ELSE (CASE WHEN c.kind='external_incoming' AND COALESCE(c.internal_deadline,'')<>'' THEN c.internal_deadline ELSE COALESCE(c.deadline,'') END) END) <= ?
		ORDER BY (CASE WHEN r.deadline_override<>'' THEN r.deadline_override ELSE (CASE WHEN c.kind='external_incoming' AND COALESCE(c.internal_deadline,'')<>'' THEN c.internal_deadline ELSE COALESCE(c.deadline,'') END) END) ASC, r.id ASC`, orgID, untilDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.ReminderTarget
	for rows.Next() {
		var t model.ReminderTarget
		var created, updated string
		var previousID, seriesID int64
		var periodic, active int
		if err := rows.Scan(&t.CaseID, &t.CaseTitle, &previousID, &seriesID, &periodic, &t.Deadline, &t.DeadlineTime, &t.CaseKind,
			&t.Recipient.ID, &t.Recipient.CaseID, &t.Recipient.OrgID,
			&t.Recipient.AssignedUserID, &t.Recipient.Status, &t.Recipient.RespondedAt,
			&created, &updated, &t.Recipient.OrgName, &t.Recipient.OrgKind, &active, &t.Recipient.AssignedUserName,
			&t.Recipient.ReminderCount, &t.Recipient.LastRemindedAt); err != nil {
			return nil, err
		}
		t.Recipient.OrgActive = active != 0
		t.CaseUID = model.Case{ID: t.CaseID, PreviousCaseID: previousID, SeriesID: seriesID, IsPeriodic: periodic != 0}.UID()
		t.Recipient.CreatedAt = ParseTime(created)
		t.Recipient.UpdatedAt = ParseTime(updated)
		out = append(out, t)
	}
	return out, rows.Err()
}
