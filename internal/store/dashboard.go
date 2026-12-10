package store

import "shokai/internal/model"

// Dashboard queries (S-02, as concretized by J-06). The dashboard
// has fixed parts (periodic due items are in periodic.go); every query goes through the same
// U-03 / C-09 visibility scope as the case list (visibility.go), so
// the dashboard never surfaces a case the user could not open from
// the list.

// PendingCase is a case awaiting approval, with the number of
// recipients still waiting for the sender's confirmation. The count
// is only meaningful for outgoing cases; incoming cases in 決裁中
// carry 0.
type PendingCase struct {
	Case    model.Case
	Pending int
}

// dashboardCaseSelect mirrors caseSelect (queries.go) with one
// extra trailing column: the count of recipients in 回答済
// (answered) / 確認中 (reviewing). Keep the shared prefix in sync
// with caseSelect.
const dashboardCaseSelect = `
SELECT c.id, c.direction, c.title, c.description, c.sender_org_id,
       COALESCE(c.owner_user_id, 0), COALESCE(c.deadline, ''), c.status,
       c.created_at, c.updated_at,
       COALESCE(o.name, ''), COALESCE(u.name, ''),
       (SELECT COUNT(*) FROM case_recipients r WHERE r.case_id = c.id),
       (SELECT COUNT(*) FROM case_recipients r WHERE r.case_id = c.id AND r.status IN ('answered', 'done')),
       (SELECT COUNT(*) FROM case_recipients r WHERE r.case_id = c.id AND r.status IN ('answered', 'reviewing'))
FROM cases c
LEFT JOIN organizations o ON o.id = c.sender_org_id
LEFT JOIN users u ON u.id = c.owner_user_id`

func scanPendingCase(row interface{ Scan(...any) error }) (PendingCase, error) {
	var pc PendingCase
	var created, updated string
	err := row.Scan(&pc.Case.ID, &pc.Case.Direction, &pc.Case.Title, &pc.Case.Description,
		&pc.Case.SenderOrgID, &pc.Case.OwnerUserID, &pc.Case.Deadline, &pc.Case.Status,
		&created, &updated, &pc.Case.SenderOrgName, &pc.Case.OwnerName,
		&pc.Case.RecipientTotal, &pc.Case.RecipientDone, &pc.Pending)
	pc.Case.CreatedAt = ParseTime(created)
	pc.Case.UpdatedAt = ParseTime(updated)
	return pc, err
}

// ListMyCases returns visible cases the user is in charge of: cases
// they own (owner_user_id) and cases where one of their
// organization's recipient rows is assigned to them. Ordered by
// deadline (cases without a deadline last), then newest first.
func (s *Store) ListMyCases(orgID, userID int64) ([]model.Case, error) {
	rows, err := s.db.Query(caseSelect+`
		WHERE `+visibleCaseCondition+`
		  AND (c.owner_user_id = ?
		       OR EXISTS (SELECT 1 FROM case_recipients r
		                  WHERE r.case_id = c.id AND r.assigned_user_id = ?))
		ORDER BY (COALESCE(c.deadline, '') = '') ASC, c.deadline ASC, c.id DESC
		LIMIT 20`, orgID, orgID, userID, userID, userID)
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

// ListPendingApprovals returns the cases awaiting approval by the
// user's side, using the same predicate as the case list's review
// filter (pendingApprovalCondition in filters.go):
//   - outgoing cases sent by the user's organization that have
//     recipients in 回答済 / 確認中 — the sender's confirmation is
//     the approval step of the 発照会 flow;
//   - incoming cases in 決裁中 addressed to the user's organization
//     — the internal approval before the answer goes out.
//
// Ordered by deadline (no-deadline last), then newest first.
func (s *Store) ListPendingApprovals(orgID, userID int64) ([]PendingCase, error) {
	rows, err := s.db.Query(dashboardCaseSelect+`
		WHERE `+visibleCaseCondition+`
		  AND `+pendingApprovalCondition+`
		ORDER BY (COALESCE(c.deadline, '') = '') ASC, c.deadline ASC, c.id DESC
		LIMIT 20`, orgID, orgID, userID, orgID, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingCase
	for rows.Next() {
		pc, err := scanPendingCase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, pc)
	}
	return out, rows.Err()
}

// ListDeadlineCases returns visible, still-open cases whose
// deadline is overdue or near: deadline <= soonLimit (an ISO date),
// which covers both overdue (deadline < today) and due-soon cases.
// Overdue is a derived display state, never a stored status (D-02).
// Terminal cases （締切・完了 / 回答済） are excluded — no work is
// pending on them. Ordered by deadline, nearest first.
func (s *Store) ListDeadlineCases(orgID, userID int64, soonLimit string) ([]model.Case, error) {
	rows, err := s.db.Query(caseSelect+`
		WHERE `+visibleCaseCondition+`
		  AND COALESCE(c.deadline, '') <> '' AND c.deadline <= ?
		  AND c.status NOT IN `+terminalCaseStatuses+`
		ORDER BY c.deadline ASC, c.id DESC
		LIMIT 20`, orgID, orgID, userID, soonLimit)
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

// ListSentProgress returns the outgoing cases sent by the user's
// organization, newest first, for the dashboard's progress summary
// （発照会の進捗要約）. The sender organization is by construction
// involved in these cases, so they are inside the visibility scope.
func (s *Store) ListSentProgress(orgID int64) ([]model.Case, error) {
	rows, err := s.db.Query(caseSelect+`
		WHERE c.direction = 'outgoing' AND c.sender_org_id = ?
		ORDER BY c.id DESC
		LIMIT 20`, orgID)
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
