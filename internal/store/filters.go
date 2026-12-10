package store

import (
	"strings"

	"shokai/internal/model"
)

// --- Saved filters (S-01, J-04) --------------------------------------

// SavedFilter is one named set of case-list conditions (S-01 as
// extended by J-04). Params is the serialized query string of the
// case-list parameters (url.Values.Encode() form) — a saved filter
// stores list parameters, never a query language. Shared filters are
// visible to every user of the owner's organization; personal ones
// only to the owner.
type SavedFilter struct {
	ID        int64
	UserID    int64
	OrgID     int64
	Name      string
	Params    string
	Shared    bool
	CreatedAt string

	// Joined fields.
	OwnerName string
}

// CreateSavedFilter inserts a saved filter for the given user.
func (s *Store) CreateSavedFilter(userID, orgID int64, name, params string, shared bool) (int64, error) {
	sharedInt := 0
	if shared {
		sharedInt = 1
	}
	res, err := s.db.Exec(`INSERT INTO saved_filters (user_id, org_id, name, params, shared)
		VALUES (?, ?, ?, ?, ?)`, userID, orgID, name, params, sharedInt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

const savedFilterSelect = `
SELECT f.id, f.user_id, f.org_id, f.name, f.params, f.shared, f.created_at,
       COALESCE(u.name, '')
FROM saved_filters f
LEFT JOIN users u ON u.id = f.user_id`

func scanSavedFilter(row interface{ Scan(...any) error }) (SavedFilter, error) {
	var f SavedFilter
	var shared int
	err := row.Scan(&f.ID, &f.UserID, &f.OrgID, &f.Name, &f.Params, &shared, &f.CreatedAt, &f.OwnerName)
	f.Shared = shared != 0
	return f, err
}

// ListSavedFilters returns the filters the user may use on the case
// list: their own filters plus the filters shared within their
// organization (J-04). Own filters come first, then shared ones,
// each in creation order.
func (s *Store) ListSavedFilters(userID, orgID int64) ([]SavedFilter, error) {
	rows, err := s.db.Query(savedFilterSelect+`
		WHERE f.user_id = ? OR (f.shared = 1 AND f.org_id = ?)
		ORDER BY (f.user_id = ?) DESC, f.id ASC`, userID, orgID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SavedFilter
	for rows.Next() {
		f, err := scanSavedFilter(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// GetSavedFilterForUser returns one saved filter when the user may
// apply it: their own, or one shared within their organization.
// Anything else is ErrNotFound, indistinguishable from a missing
// filter.
func (s *Store) GetSavedFilterForUser(id, userID, orgID int64) (SavedFilter, error) {
	return scanSavedFilter(s.db.QueryRow(savedFilterSelect+`
		WHERE f.id = ? AND (f.user_id = ? OR (f.shared = 1 AND f.org_id = ?))`,
		id, userID, orgID))
}

// DeleteSavedFilter removes a saved filter. Only the owner may
// delete it (a shared filter stays deletable only by its owner, not
// by colleagues who can use it).
func (s *Store) DeleteSavedFilter(id, userID int64) error {
	_, err := s.db.Exec(`DELETE FROM saved_filters WHERE id = ? AND user_id = ?`, id, userID)
	return err
}

// --- Case list filtering (S-01) --------------------------------------

// terminalCaseStatuses are the statuses after which a case no
// longer has work pending: an outgoing case that is closed, an
// incoming case that is answered, and a cancelled case either way.
// Deadline emphasis (overdue / due-soon) does not apply to them
// (D-02: the emphasis targets work still to be done), and none of
// them sits on the dashboard — a 中止・無効 case stays findable in
// the case list, it does not keep asking for work.
const terminalCaseStatuses = `('closed', 'answered', 'cancelled')`

// resolvedRecipientStatuses are the rows that need nothing more
// （完了・該当なし・対象外）; model.RecipientIsResolved in SQL.
const resolvedRecipientStatuses = `('done', 'not_applicable', 'excluded')`

// effectiveDeadlineExpr is model.Case.EffectiveDeadline in SQL:
// an external incoming case is chased by its internal deadline
// when one is set, everything else by its deadline. ” = none.
const effectiveDeadlineExpr = `(CASE WHEN c.kind='external_incoming' AND COALESCE(c.internal_deadline,'')<>'' THEN c.internal_deadline ELSE COALESCE(c.deadline,'') END)`

// actionWaitingCondition selects cases the viewing user's own unit
// still has to act on as a recipient （自部署の対応待ち）: its row is
// sent / drafting / returned on a case that is neither terminal nor
// still a draft. Not-sent rows are excluded — a draft has not been
// issued to anyone, and incoming recipients start as sent, so
// nothing real is hidden by that. Unassigned rows are included on
// purpose: nobody being named is exactly what the unit must see.
// Argument: orgID.
const actionWaitingCondition = `(c.status NOT IN ` + terminalCaseStatuses + ` AND c.status <> 'draft' AND EXISTS (
	SELECT 1 FROM case_recipients wr
	WHERE wr.case_id = c.id AND wr.org_id = ? AND wr.status IN ('sent', 'drafting', 'returned')
))`

// myOpenCasesCondition is the dashboard's 自分の担当案件: cases the
// user owns or is the named recipient assignee of, still open. A
// resolved row （完了・該当なし・対象外） does not keep a case on the
// assignee's list — the consolidating unit may still have to close
// the case, but that is the owner's work, and the owner leg covers
// it. Arguments: userID, userID.
const myOpenCasesCondition = `(c.status NOT IN ` + terminalCaseStatuses + ` AND (c.owner_user_id = ?
	OR EXISTS (SELECT 1 FROM case_recipients mr
	           WHERE mr.case_id = c.id AND mr.assigned_user_id = ?
	             AND mr.status NOT IN ` + resolvedRecipientStatuses + `)))`

// CaseFilter carries the case-list conditions of S-01: direction,
// title keyword, status, owner, and deadline state. Deadline is "",
// "overdue" or "soon"; Review selects cases awaiting the user's
// side's approval （確認待ち・承認手続き中， the same predicate as the dashboard's
// approval part, J-06). Today and SoonLimit are ISO dates
// ("2006-01-02") bounding the deadline conditions; they are part of
// the filter so stored queries stay deterministic for the caller.
type CaseFilter struct {
	Direction   string
	Kind        string
	Query       string
	Status      string
	OwnerUserID int64
	Deadline    string
	Review      bool
	// Dashboard work-list conditions, so a truncated dashboard
	// section can link to exactly the same set in the case list.
	// All three exclude terminal cases.
	Waiting       bool // 自部署の対応待ち (own-unit recipient row still to act on)
	Mine          bool // 自分の担当案件 (owned or assigned, still open)
	Consolidating bool // 自部署が取りまとめる未完了案件
	Today         string
	SoonLimit     string
	// SoonDays, when > 0, is the due-soon window the caller asked
	// for explicitly (the dashboard's 今後14日） instead of the
	// configured default; the web layer derives SoonLimit from it
	// and carries it in links and saved filters.
	SoonDays int
}

// pendingApprovalCondition selects cases awaiting approval by the
// viewing user's side:
//   - cases consolidated by the user's organization with at least
//     one recipient in 回答済 (answered) or 確認中 (reviewing) — the
//     consolidating unit's confirmation step (an incoming case's
//     department submissions count here too);
//   - incoming cases in 承認手続き中 (in_review) consolidated by the
//     user's organization — the internal approval before answering.
//
// Terminal cases are out: a closed case keeps its answered rows as
// the record, and they must not sit in 確認待ち for the next five
// years. Drafts are out too — nothing has been issued yet.
//
// Arguments: orgID, orgID.
const pendingApprovalCondition = `(c.status NOT IN ` + terminalCaseStatuses + ` AND c.status <> 'draft' AND (
	(c.owner_org_id = ? AND EXISTS (
		SELECT 1 FROM case_recipients pr
		WHERE pr.case_id = c.id AND pr.status IN ('answered', 'reviewing')
	))
	OR (c.direction = 'incoming' AND c.status = 'in_review' AND c.owner_org_id = ?)
))`

// SearchCases returns the cases visible to the user (the U-03 /
// C-09 visibility scope of ListCases) that also match the filter,
// newest first.
func (s *Store) SearchCases(f CaseFilter, orgID, userID int64) ([]model.Case, error) {
	q := caseSelect + ` WHERE ` + visibleCaseCondition
	args := []any{orgID, orgID, userID}
	if f.Direction != "" {
		q += ` AND c.direction = ?`
		args = append(args, f.Direction)
	}
	if f.Kind != "" {
		q += ` AND c.kind = ?`
		args = append(args, f.Kind)
	}
	if f.Status != "" {
		q += ` AND c.status = ?`
		args = append(args, f.Status)
	}
	if f.OwnerUserID > 0 {
		q += ` AND c.owner_user_id = ?`
		args = append(args, f.OwnerUserID)
	}
	switch f.Deadline {
	case "overdue":
		q += ` AND ` + effectiveDeadlineExpr + ` <> '' AND ` + effectiveDeadlineExpr + ` < ?
			AND c.status NOT IN ` + terminalCaseStatuses
		args = append(args, f.Today)
	case "soon":
		q += ` AND ` + effectiveDeadlineExpr + ` <> '' AND ` + effectiveDeadlineExpr + ` >= ? AND ` + effectiveDeadlineExpr + ` <= ?
			AND c.status NOT IN ` + terminalCaseStatuses
		args = append(args, f.Today, f.SoonLimit)
	}
	if f.Review {
		q += ` AND ` + pendingApprovalCondition
		args = append(args, orgID, orgID)
	}
	if f.Waiting {
		q += ` AND ` + actionWaitingCondition
		args = append(args, orgID)
	}
	if f.Mine {
		q += ` AND ` + myOpenCasesCondition
		args = append(args, userID, userID)
	}
	if f.Consolidating {
		q += ` AND c.owner_org_id = ? AND c.status NOT IN ` + terminalCaseStatuses
		args = append(args, orgID)
	}
	q += ` ORDER BY c.id DESC`
	rows, err := s.db.Query(q, args...)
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
		if f.Query == "" || caseMatchesQuery(c, f.Query) {
			out = append(out, c)
		}
	}
	return out, rows.Err()
}

// caseMatchesQuery applies the keyword after the visibility-scoped
// SQL query. Keeping this in Go lets search use model.Case.UID
// itself, rather than duplicating UID derivation in SQL. Matching
// is literal, partial and case-insensitive across title, document
// number, basis and UID (so P42, SHK-P42, 000123 and a full UID all
// work, and % or _ are ordinary characters).
func caseMatchesQuery(c model.Case, query string) bool {
	q := strings.ToLower(query)
	for _, v := range []string{c.Title, c.DocNumber, c.Basis, c.UID()} {
		if strings.Contains(strings.ToLower(v), q) {
			return true
		}
	}
	return false
}
