package store

import (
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

// ActionWaiting is the dashboard's limited own-unit worklist plus
// counts over the whole set, not just the rows that fit. Returned
// and Overdue can overlap: a 差し戻し past its deadline is both.
type ActionWaiting struct {
	Items    []ActionItem
	Total    int
	Returned int
	Overdue  int
}

// inMarks is an IN list's placeholders and arguments, for the
// bounded ID sets a page or a section already holds.
func inMarks(ids []int64) (string, []any) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return strings.TrimSuffix(strings.Repeat("?,", len(ids)), ","), args
}

// casesByID loads whole cases for a bounded ID set in one query.
func (s *Store) casesByID(ids []int64) (map[int64]model.Case, error) {
	marks, args := inMarks(ids)
	found, err := s.queryCases(caseSelect+` WHERE c.id IN (`+marks+`)`, args...)
	if err != nil {
		return nil, err
	}
	byID := map[int64]model.Case{}
	for _, c := range found {
		byID[c.ID] = c
	}
	return byID, nil
}

// queryDashboardCases runs one section: the matching IDs in
// deadline order — their number is the total, the first
// DashboardSectionLimit the rows shown — so a section's condition
// runs once, not once to count and again to list. where is a
// condition on cases c (without WHERE); args are its arguments.
func (s *Store) queryDashboardCases(where string, args []any) ([]model.Case, int, error) {
	where = `c.archived_at IS NULL AND (` + where + `)` // archived is out of daily work (0026)
	// IDs first: sorting 16,000 open cases must not run caseSelect's
	// progress subqueries for every one, and 16,000 bare IDs are
	// trivial (the case list pages the same way).
	rows, err := s.db.Query(`SELECT c.id FROM cases c WHERE `+where+deadlineOrder, args...)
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
	total := len(ids)
	if len(ids) > DashboardSectionLimit {
		ids = ids[:DashboardSectionLimit]
	}
	if len(ids) == 0 {
		return nil, total, nil
	}
	byID, err := s.casesByID(ids)
	if err != nil {
		return nil, 0, err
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
// 自部署の対応待ち, without the date-derived counts.
func (s *Store) ListActionWaiting(orgID int64) ([]ActionItem, int, error) {
	waiting, err := s.listActionWaiting(orgID, "")
	return waiting.Items, waiting.Total, err
}

// ListActionWaitingForDashboard is ListActionWaiting plus the
// returned / overdue counts over the whole set. today is an ISO
// date; overdue uses the same date-only rule as ListOverdueCases
// (the row's chasing date, exception deadline included, is before
// today).
//
// The set is the user's own unit's recipient rows that still need
// action (actionWaitingCondition in filters.go — sent / drafting /
// returned, case neither terminal nor draft, unassigned rows
// included). 差し戻し rows come first: work somebody already
// submitted once and had sent back is the easiest to believe is
// finished, so it must not sit below the section limit behind
// earlier deadlines. Within returned and within the rest, rows are
// in chasing-deadline order with no-deadline last; overdue rows
// also keep their place in the separate 期限超過 section. This is the
// unit's worklist, not the person's: an inquiry nobody has picked
// up must be visible to everyone in the unit, viewers included
// (they just cannot submit).
func (s *Store) ListActionWaitingForDashboard(orgID int64, today string) (ActionWaiting, error) {
	return s.listActionWaiting(orgID, today)
}

func (s *Store) listActionWaiting(orgID int64, today string) (ActionWaiting, error) {
	// One row per recipient row; a unit has at most one row per
	// case, so this matches the case-list waiting filter's set.
	// Status and chasing date ride along with the IDs this query
	// already scans in full, so the counts cost no second query.
	where := `c.archived_at IS NULL AND c.status NOT IN ` + terminalCaseStatuses + ` AND c.status <> 'draft'
		AND r.org_id = ? AND r.status IN ('sent', 'drafting', 'returned')`
	rows, err := s.db.Query(`SELECT c.id, r.id, r.status, `+recipientDeadlineExpr+` FROM cases c JOIN case_recipients r ON r.case_id = c.id
		WHERE `+where+` ORDER BY (r.status = 'returned') DESC, (`+recipientDeadlineExpr+` = '') ASC, `+recipientDeadlineExpr+` ASC, c.id DESC`, orgID)
	if err != nil {
		return ActionWaiting{}, err
	}
	var waiting ActionWaiting
	var ids [][2]int64
	for rows.Next() {
		var pair [2]int64
		var status, deadline string
		if err := rows.Scan(&pair[0], &pair[1], &status, &deadline); err != nil {
			rows.Close()
			return ActionWaiting{}, err
		}
		if status == model.RecipientReturned {
			waiting.Returned++
		}
		if today != "" && deadline != "" && deadline < today {
			waiting.Overdue++
		}
		ids = append(ids, pair)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return ActionWaiting{}, err
	}
	rows.Close()
	waiting.Total = len(ids)
	if len(ids) > DashboardSectionLimit {
		ids = ids[:DashboardSectionLimit]
	}
	if len(ids) == 0 {
		return waiting, nil
	}
	caseIDs := make([]int64, len(ids))
	recIDs := make([]int64, len(ids))
	for i, pair := range ids {
		caseIDs[i], recIDs[i] = pair[0], pair[1]
	}
	cases, err := s.casesByID(caseIDs)
	if err != nil {
		return ActionWaiting{}, err
	}
	marks, args := inMarks(recIDs)
	recRows, err := s.db.Query(recipientSelect+` WHERE r.id IN (`+marks+`)`, args...)
	if err != nil {
		return ActionWaiting{}, err
	}
	recs := map[int64]model.Recipient{}
	for recRows.Next() {
		rec, err := scanRecipient(recRows)
		if err != nil {
			recRows.Close()
			return ActionWaiting{}, err
		}
		recs[rec.ID] = rec
	}
	if err := recRows.Err(); err != nil {
		recRows.Close()
		return ActionWaiting{}, err
	}
	recRows.Close()
	waiting.Items = make([]ActionItem, 0, len(ids))
	for _, pair := range ids {
		if c, ok := cases[pair[0]]; ok {
			if rec, ok := recs[pair[1]]; ok {
				waiting.Items = append(waiting.Items, ActionItem{Case: c, Recipient: rec})
			}
		}
	}
	return waiting, nil
}

// ListMyCases returns the user's still-open cases
// (myOpenCasesCondition): cases they own and cases whose recipient
// row is assigned to them, terminal cases excluded.
func (s *Store) ListMyCases(orgID, userID int64) ([]model.Case, int, error) {
	return s.queryDashboardCases(visibleCaseSetCondition+` AND `+myOpenCasesCondition,
		[]any{orgID, orgID, orgID, userID, userID, userID})
}

// ListPendingApprovals returns the cases awaiting approval by the
// user's side, using the same predicate as the case list's review
// filter (pendingApprovalCondition in filters.go). Terminal cases
// are excluded there, so a closed case's answered rows do not keep
// it in 確認待ち.
func (s *Store) ListPendingApprovals(orgID, userID int64) ([]PendingCase, int, error) {
	cases, total, err := s.queryDashboardCases(visibleCaseSetCondition+` AND `+pendingApprovalCondition,
		[]any{orgID, orgID, orgID, userID, orgID, orgID})
	if err != nil {
		return nil, 0, err
	}
	counts := map[int64]int{}
	if len(cases) > 0 {
		ids := make([]int64, len(cases))
		for i, c := range cases {
			ids[i] = c.ID
		}
		marks, args := inMarks(ids)
		rows, err := s.db.Query(`SELECT case_id, COUNT(*) FROM case_recipients
			WHERE case_id IN (`+marks+`) AND status IN ('answered','reviewing') GROUP BY case_id`, args...)
		if err != nil {
			return nil, 0, err
		}
		for rows.Next() {
			var id int64
			var n int
			if err := rows.Scan(&id, &n); err != nil {
				rows.Close()
				return nil, 0, err
			}
			counts[id] = n
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, 0, err
		}
		rows.Close()
	}
	out := make([]PendingCase, 0, len(cases))
	for _, c := range cases {
		out = append(out, PendingCase{Case: c, Pending: counts[c.ID]})
	}
	return out, total, nil
}

// ListOverdueCases returns visible, still-open cases whose
// effective deadline is before today (an ISO date). Overdue is a
// derived display state, never a stored status (D-02).
func (s *Store) ListOverdueCases(orgID, userID int64, today string) ([]model.Case, int, error) {
	return s.queryDashboardCases(visibleCaseSetCondition+`
		AND `+effectiveDeadlineExpr+` <> '' AND `+effectiveDeadlineExpr+` < ?
		AND c.status NOT IN `+terminalCaseStatuses,
		[]any{orgID, orgID, orgID, userID, today})
}

// ListUpcomingCases returns visible, still-open cases whose
// effective deadline falls in [today, limit] — the dashboard's
// 今後14日 (the caller passes today + DashboardUpcomingDays).
// Overdue cases are their own section, never mixed in here: one
// list where last month's misses bury next week's deadlines helps
// nobody.
func (s *Store) ListUpcomingCases(orgID, userID int64, today, limit string) ([]model.Case, int, error) {
	return s.queryDashboardCases(visibleCaseSetCondition+`
		AND `+effectiveDeadlineExpr+` <> '' AND `+effectiveDeadlineExpr+` >= ? AND `+effectiveDeadlineExpr+` <= ?
		AND c.status NOT IN `+terminalCaseStatuses,
		[]any{orgID, orgID, orgID, userID, today, limit})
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
