package store

import (
	"shokai/internal/model"
)

// In-app notifications (requirement N-01).
//
// Creation is centralized here: event sites in the web layer
// resolve the recipient user IDs (using the helpers below) and call
// NotifyUsers exactly once per event, so future events plug in by
// adding one call site — never by writing SQL elsewhere.
//
// Recipient-resolution helpers in this file share one notion:
// "organization workers" are the non-disabled users of an
// organization whose role does the work — 管理者 (admin), 発照会担当
// (sender) and 回答者 (responder; the legacy "member" role counts as
// responder). 閲覧者 (viewer) is a read-only role and is never a
// notification target.

// NotifyUsers inserts one notification row per user. The caller
// passes already-resolved user IDs; duplicates are the caller's
// responsibility to avoid (the web layer's fan-out helper dedupes).
// caseID 0 stores NULL (notification not tied to a case).
func (s *Store) NotifyUsers(userIDs []int64, caseID int64, kind, body string) error {
	if len(userIDs) == 0 {
		return nil
	}
	var cid any
	if caseID > 0 {
		cid = caseID
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, uid := range userIDs {
		// Revalidate at write time: current internal worker, and for a
		// case, current visibility (transferred/viewer/inactive old
		// owners and draft recipients receive nothing).
		q := `INSERT INTO notifications (user_id, case_id, kind, body)
			SELECT u.id, ?, ?, ? FROM users u JOIN organizations o ON o.id=u.org_id AND o.kind='internal'
			WHERE u.id=? AND u.disabled=0 AND u.role IN ('admin','staff','sender','responder','member')`
		args := []any{cid, kind, body, uid}
		if caseID > 0 {
			q += ` AND EXISTS (SELECT 1 FROM cases c WHERE c.id=? AND (u.org_id IN (c.sender_org_id,c.owner_org_id)
				OR (c.status<>'draft' AND EXISTS (SELECT 1 FROM case_recipients vr WHERE vr.case_id=c.id AND vr.org_id=u.org_id))
				OR EXISTS (SELECT 1 FROM case_watchers vw WHERE vw.case_id=c.id AND vw.user_id=u.id)))`
			args = append(args, caseID)
		}
		if _, err := tx.Exec(q, args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListNotifications returns a user's notifications, newest first.
func (s *Store) ListNotifications(userID int64, limit int) ([]model.Notification, error) {
	rows, err := s.db.Query(`
		SELECT n.id, n.user_id, COALESCE(n.case_id, 0), n.kind, n.body,
		       n.is_read, n.created_at, COALESCE(c.title, ''),
		       COALESCE(c.previous_case_id, 0), COALESCE(c.series_id, 0), COALESCE(c.is_periodic, 0), CASE WHEN n.case_id IS NULL THEN 1 WHEN c.id IS NOT NULL AND (nu.org_id IN (c.sender_org_id,c.owner_org_id) OR (c.status<>'draft' AND EXISTS (SELECT 1 FROM case_recipients vr WHERE vr.case_id=c.id AND vr.org_id=nu.org_id)) OR EXISTS (SELECT 1 FROM case_watchers vw WHERE vw.case_id=c.id AND vw.user_id=nu.id)) THEN 1 ELSE 0 END
		FROM notifications n JOIN users nu ON nu.id=n.user_id
		LEFT JOIN cases c ON c.id = n.case_id
		WHERE n.user_id = ?
		ORDER BY n.id DESC LIMIT ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Notification
	for rows.Next() {
		var n model.Notification
		var isRead, periodic, visible int
		var previousID, seriesID int64
		var created string
		if err := rows.Scan(&n.ID, &n.UserID, &n.CaseID, &n.Kind, &n.Body,
			&isRead, &created, &n.CaseTitle, &previousID, &seriesID, &periodic, &visible); err != nil {
			return nil, err
		}
		n.IsRead = isRead != 0
		if visible == 0 {
			n.CaseID, n.CaseTitle, n.Body = 0, "", "現在はアクセスできない案件に関する通知です"
		}
		if n.CaseID != 0 {
			n.CaseUID = model.Case{ID: n.CaseID, PreviousCaseID: previousID, SeriesID: seriesID, IsPeriodic: periodic != 0}.UID()
		}
		n.CreatedAt = ParseTime(created)
		out = append(out, n)
	}
	return out, rows.Err()
}

// CountUnreadNotifications returns the user's unread count — the
// number shown in the header indicator.
func (s *Store) CountUnreadNotifications(userID int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE user_id = ? AND is_read = 0`,
		userID).Scan(&n)
	return n, err
}

// MarkNotificationRead marks one notification read. It is scoped to
// the owning user: a notification ID belonging to someone else
// matches nothing.
func (s *Store) MarkNotificationRead(userID, notificationID int64) error {
	_, err := s.db.Exec(`UPDATE notifications SET is_read = 1 WHERE id = ? AND user_id = ?`,
		notificationID, userID)
	return err
}

// MarkAllNotificationsRead marks every notification of the user
// read ("mark all read" on the notifications page).
func (s *Store) MarkAllNotificationsRead(userID int64) error {
	_, err := s.db.Exec(`UPDATE notifications SET is_read = 1 WHERE user_id = ?`, userID)
	return err
}

// GetNotification returns one notification of the user (used by
// the click-through handler to find its case). Scoped to the user,
// like MarkNotificationRead.
func (s *Store) GetNotification(userID, notificationID int64) (model.Notification, error) {
	var n model.Notification
	var isRead, periodic, visible int
	var previousID, seriesID int64
	var created string
	err := s.db.QueryRow(`
		SELECT n.id, n.user_id, COALESCE(n.case_id, 0), n.kind, n.body,
		       n.is_read, n.created_at, COALESCE(c.title, ''),
		       COALESCE(c.previous_case_id, 0), COALESCE(c.series_id, 0), COALESCE(c.is_periodic, 0), CASE WHEN n.case_id IS NULL THEN 1 WHEN c.id IS NOT NULL AND (nu.org_id IN (c.sender_org_id,c.owner_org_id) OR (c.status<>'draft' AND EXISTS (SELECT 1 FROM case_recipients vr WHERE vr.case_id=c.id AND vr.org_id=nu.org_id)) OR EXISTS (SELECT 1 FROM case_watchers vw WHERE vw.case_id=c.id AND vw.user_id=nu.id)) THEN 1 ELSE 0 END
		FROM notifications n JOIN users nu ON nu.id=n.user_id
		LEFT JOIN cases c ON c.id = n.case_id
		WHERE n.id = ? AND n.user_id = ?`, notificationID, userID).
		Scan(&n.ID, &n.UserID, &n.CaseID, &n.Kind, &n.Body,
			&isRead, &created, &n.CaseTitle, &previousID, &seriesID, &periodic, &visible)
	n.IsRead = isRead != 0
	if visible == 0 {
		n.CaseID, n.CaseTitle, n.Body = 0, "", "現在はアクセスできない案件に関する通知です"
	}
	if n.CaseID != 0 {
		n.CaseUID = model.Case{ID: n.CaseID, PreviousCaseID: previousID, SeriesID: seriesID, IsPeriodic: periodic != 0}.UID()
	}
	n.CreatedAt = ParseTime(created)
	return n, err
}

// OrgWorkerIDs returns the IDs of an organization's "workers":
// non-disabled users with the admin, sender or responder roles
// (see the file header for the definition). Ordered by user ID so
// fan-out is deterministic.
func (s *Store) OrgWorkerIDs(orgID int64) ([]int64, error) {
	return orgWorkerIDsQ(s.db, orgID)
}

func orgWorkerIDsQ(q querier, orgID int64) ([]int64, error) {
	rows, err := q.Query(`
		SELECT id FROM users
		WHERE org_id = ? AND disabled = 0
		  AND role IN ('admin','staff','sender','responder','member')
		  AND EXISTS (SELECT 1 FROM organizations o WHERE o.id=users.org_id AND o.kind='internal')
		ORDER BY id`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// OrgWorkerIDsFor is OrgWorkerIDs for many units at once: issuing
// to 180 units, or completing them in bulk, resolved and notified
// a unit at a time — 180 transactions, each fsynced, for one
// event (load test). The caller hands the whole set to NotifyUsers
// once. Duplicate and unknown unit IDs are harmless.
func (s *Store) OrgWorkerIDsFor(orgIDs []int64) ([]int64, error) {
	if len(orgIDs) == 0 {
		return nil, nil
	}
	marks, args := inMarks(orgIDs)
	rows, err := s.db.Query(`
		SELECT id FROM users
		WHERE org_id IN (`+marks+`) AND disabled = 0
		  AND role IN ('admin','staff','sender','responder','member')
		  AND EXISTS (SELECT 1 FROM organizations o WHERE o.id=users.org_id AND o.kind='internal')
		ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// WatcherIDs returns the IDs of a case's watchers (C-09) who can
// actually receive notifications — disabled accounts are excluded.
func (s *Store) WatcherIDs(caseID int64) ([]int64, error) {
	rows, err := s.db.Query(`
		SELECT w.user_id FROM case_watchers w
		JOIN organizations wo ON wo.id=(SELECT org_id FROM users WHERE id=w.user_id) AND wo.kind='internal'
		JOIN users u ON u.id = w.user_id
		WHERE w.case_id = ? AND u.disabled = 0 AND u.role IN ('admin','staff','sender','responder','member')
		ORDER BY w.user_id`, caseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ActionWaitingCaseIDs reports, for a bounded set of cases a page
// already holds, which ones the given unit still has to record a
// submission for: its own recipient row is sent / drafting /
// returned on a case that is neither draft, terminal nor archived
// (the dashboard waiting set, dashboard.go). It exists so a
// notification can open the submission screen only while there is
// still something to record — a row since answered, completed,
// excepted or taken off the case falls back to the case itself.
// Scoped to the unit's own row, so it can never say anything about
// another unit's work, and a legacy external-outgoing record is
// never in it (its recipients are outside; /submit sends those to
// the case page anyway). Duplicate and unknown IDs are harmless.
func (s *Store) ActionWaitingCaseIDs(orgID int64, caseIDs []int64) (map[int64]bool, error) {
	out := map[int64]bool{}
	seen := map[int64]bool{}
	var ids []int64
	for _, id := range caseIDs {
		if id > 0 && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	marks, args := inMarks(ids)
	args = append([]any{orgID}, args...)
	rows, err := s.db.Query(`SELECT c.id FROM cases c JOIN case_recipients r ON r.case_id = c.id
		WHERE r.org_id = ? AND c.id IN (`+marks+`)
		  AND c.archived_at IS NULL AND c.status NOT IN `+terminalCaseStatuses+` AND c.status <> 'draft'
		  AND c.kind <> 'external_outgoing'
		  AND r.status IN ('sent', 'drafting', 'returned')`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
