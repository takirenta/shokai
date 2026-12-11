package store

import (
	"fmt"
	"strings"

	"shokai/internal/model"
)

// Dashboard queries (S-02, as concretized by J-06). The dashboard
// has fixed parts (periodic due items are in periodic.go); every
// query goes through the same U-03 / C-09 visibility scope as the
// case list (visibility.go), so the dashboard never surfaces a case
// the user could not open from the list.
//
// Work sections show open work only. Terminal cases （締切・完了 /
// 提出済） stay in the case list as the record, but they never sit
// on the dashboard: after five years the landing page would
// otherwise be nothing but finished cases, and the ledger would be
// abandoned for a spreadsheet. The periodic prompts are the one
// exception — a finished latest edition is exactly what says the
// next one is due.
//
// Every section returns its total alongside the limited rows, so
// the page can say 全N件中M件 instead of truncating silently. The
// conditions are shared with the case-list filter (filters.go), so
// each section's "see all" link lands on the same set.

// DashboardSectionLimit caps each dashboard work section.
const DashboardSectionLimit = 20

// DashboardUpcomingDays is the dashboard's 今後14日 window. It is
// fixed at 14 days on purpose, separate from the case list's
// configurable 期限間近 threshold: the landing page answers "what
// lands in the next two weeks", whatever that setting says.
const DashboardUpcomingDays = 14

// deadlineOrder sorts by effective deadline, no-deadline last.
const deadlineOrder = ` ORDER BY (` + effectiveDeadlineExpr + ` = '') ASC, ` + effectiveDeadlineExpr + ` ASC, c.id DESC`

// PendingCase is a case awaiting approval, with the number of
// recipients still waiting for the consolidating unit's
// confirmation. An incoming case in 承認手続き中 with nothing left
// to confirm carries 0.
type PendingCase struct {
	Case    model.Case
	Pending int
}

// ActionItem is one 自部署の対応待ち row: the case plus the user's
// own unit's recipient row, so the dashboard can link straight to
// that row's submission / answer page and name its assignee (or
// the lack of one).
type ActionItem struct {
	Case      model.Case
	Recipient model.Recipient
}

// queryDashboardCases runs one section: the total count of the
// condition, then the limited rows in deadline order. where is a
// condition on cases c (without WHERE); args are its arguments.
func (s *Store) queryDashboardCases(where string, args []any) ([]model.Case, int, error) {
	where = `c.archived_at IS NULL AND (` + where + `)` // archived is out of daily work (0026)
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM cases c WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	// IDs first: sorting 16,000 open cases must not run caseSelect's
	// progress subqueries for every one before LIMIT.
	rows, err := s.db.Query(`SELECT c.id FROM cases c WHERE `+where+deadlineOrder+fmt.Sprintf(` LIMIT %d`, DashboardSectionLimit), args...)
	if err != nil {
		return nil, 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, err
	}
	rows.Close()
	if len(ids) == 0 {
		return nil, total, nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	idArgs := make([]any, len(ids))
	for i, id := range ids {
		idArgs[i] = id
	}
	found, err := s.queryCases(caseSelect+` WHERE c.id IN (`+marks+`)`, idArgs...)
	if err != nil {
		return nil, 0, err
	}
	byID := map[int64]model.Case{}
	for _, c := range found {
		byID[c.ID] = c
	}
	out := make([]model.Case, 0, len(ids))
	for _, id := range ids {
		if c, ok := byID[id]; ok {
			out = append(out, c)
		}
	}
	return out, total, nil
}

// ListActionWaiting returns the dashboard's first section,
// 自部署の対応待ち: the user's own unit's recipient rows that still
// need action (actionWaitingCondition in filters.go — sent /
// drafting / returned, case neither terminal nor draft, unassigned
// rows included), in effective-deadline order with no-deadline
// last. This is the unit's worklist, not the person's: an inquiry
// nobody has picked up must be visible to everyone in the unit,
// viewers included (they just cannot submit).
func (s *Store) ListActionWaiting(orgID int64) ([]ActionItem, int, error) {
	// One row per recipient row; a unit has at most one row per
	// case, so this matches the case-list waiting filter's set.
	where := `c.archived_at IS NULL AND c.status NOT IN ` + terminalCaseStatuses + ` AND c.status <> 'draft'
		AND r.org_id = ? AND r.status IN ('sent', 'drafting', 'returned')`
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM cases c JOIN case_recipients r ON r.case_id = c.id WHERE `+where, orgID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.Query(`SELECT c.id, r.id FROM cases c JOIN case_recipients r ON r.case_id = c.id
		WHERE `+where+` ORDER BY (`+recipientDeadlineExpr+` = '') ASC, `+recipientDeadlineExpr+` ASC, c.id DESC`+fmt.Sprintf(` LIMIT %d`, DashboardSectionLimit), orgID)
	if err != nil {
		return nil, 0, err
	}
	var ids [][2]int64
	for rows.Next() {
		var pair [2]int64
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			rows.Close()
			return nil, 0, err
		}
		ids = append(ids, pair)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, err
	}
	rows.Close() // one SQLite connection: finish rows before the lookups
	out := make([]ActionItem, 0, len(ids))
	for _, pair := range ids {
		c, err := s.GetCase(pair[0])
		if err != nil {
			return nil, 0, err
		}
		rec, err := s.GetRecipient(pair[1])
		if err != nil {
			return nil, 0, err
		}
		out = append(out, ActionItem{Case: c, Recipient: rec})
	}
	return out, total, nil
}

// ListMyCases returns the user's still-open cases
// (myOpenCasesCondition): cases they own and cases whose recipient
// row is assigned to them, terminal cases excluded.
func (s *Store) ListMyCases(orgID, userID int64) ([]model.Case, int, error) {
	return s.queryDashboardCases(visibleCaseCondition+` AND `+myOpenCasesCondition,
		[]any{orgID, orgID, userID, userID, userID})
}

// ListPendingApprovals returns the cases awaiting approval by the
// user's side, using the same predicate as the case list's review
// filter (pendingApprovalCondition in filters.go). Terminal cases
// are excluded there, so a closed case's answered rows do not keep
// it in 確認待ち.
func (s *Store) ListPendingApprovals(orgID, userID int64) ([]PendingCase, int, error) {
	cases, total, err := s.queryDashboardCases(visibleCaseCondition+` AND `+pendingApprovalCondition,
		[]any{orgID, orgID, userID, orgID, orgID})
	if err != nil {
		return nil, 0, err
	}
	out := make([]PendingCase, 0, len(cases))
	for _, c := range cases {
		item := PendingCase{Case: c}
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM case_recipients WHERE case_id=? AND status IN ('answered','reviewing')`, c.ID).Scan(&item.Pending); err != nil {
			return nil, 0, err
		}
		out = append(out, item)
	}
	return out, total, nil
}

// ListOverdueCases returns visible, still-open cases whose
// effective deadline is before today (an ISO date). Overdue is a
// derived display state, never a stored status (D-02).
func (s *Store) ListOverdueCases(orgID, userID int64, today string) ([]model.Case, int, error) {
	return s.queryDashboardCases(visibleCaseCondition+`
		AND `+effectiveDeadlineExpr+` <> '' AND `+effectiveDeadlineExpr+` < ?
		AND c.status NOT IN `+terminalCaseStatuses,
		[]any{orgID, orgID, userID, today})
}

// ListUpcomingCases returns visible, still-open cases whose
// effective deadline falls in [today, limit] — the dashboard's
// 今後14日 (the caller passes today + DashboardUpcomingDays).
// Overdue cases are their own section, never mixed in here: one
// list where last month's misses bury next week's deadlines helps
// nobody.
func (s *Store) ListUpcomingCases(orgID, userID int64, today, limit string) ([]model.Case, int, error) {
	return s.queryDashboardCases(visibleCaseCondition+`
		AND `+effectiveDeadlineExpr+` <> '' AND `+effectiveDeadlineExpr+` >= ? AND `+effectiveDeadlineExpr+` <= ?
		AND c.status NOT IN `+terminalCaseStatuses,
		[]any{orgID, orgID, userID, today, limit})
}

// ListSentProgress returns the still-open cases consolidated by the
// user's organization, in effective-deadline order, for the
// dashboard's progress summary （取りまとめ案件の進捗要約）. Closed and
// submitted cases drop out: their progress is history, readable in
// the case list. Drafts stay — issuing them is open work. The
// consolidating unit is by construction involved in these cases,
// so they are inside the visibility scope.
func (s *Store) ListSentProgress(orgID int64) ([]model.Case, int, error) {
	return s.queryDashboardCases(`c.owner_org_id = ? AND c.status NOT IN `+terminalCaseStatuses,
		[]any{orgID})
}
