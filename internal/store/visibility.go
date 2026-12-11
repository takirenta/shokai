package store

import (
	"database/sql"
	"strings"

	"shokai/internal/model"
)

// Organization-level access control (requirements U-03, NF-14) and
// watchers （関係者， C-09).
//
// Read visibility: a user may see a case when
//   - their organization is involved in it — the case's sender or
//     consolidating unit is the user's exact unit, or the user's
//     organization is one of the case's recipients —, or
//   - the user is registered as a watcher （関係者） of the case.
//     Watchers are people, not organizations, and may belong to an
//     organization that is not involved at all (e.g. a supervisor or
//     a related-department contact).
//
// A draft is not issued: recipient organizations gain no read or
// write access until its status leaves draft. The owner/sender and
// explicit watchers (read only) keep access.
//
// The organization clause covers both directions — for an incoming
// case the sender is the external organization and the user's
// organization appears as the (sole) recipient.
//
// The 管理者 role follows the same rule. Architecture §3.2 makes the
// organization the top-level separation unit and states that answer
// data is readable only by the answering organization and the
// sending organization; its "全案件の閲覧" for 管理者 is read as
// "all cases of the administrator's own organization" (i.e. not
// limited to personally owned/assigned cases), not as a global
// see-everything scope. U-03 likewise has no administrator exception.
//
// Watchers get READ access only. Write paths (answering, status
// changes, comments) must use the organization-only predicate
// (GetCaseInvolved): a watcher who is not otherwise involved through
// their organization cannot mutate the case. (Answering and
// recipient review carry their own stricter checks on top.)
//
// Every user-facing path must go through the scoped queries built
// on these fragments (ListCases, GetCaseVisible, GetCaseInvolved) so
// an invisible case is indistinguishable from a nonexistent one
// (the handlers answer 404).

// involvedCaseCondition is the organization-only fragment: the
// case's sender organization is the user's organization, or the
// user's organization is one of its recipients.
// Arguments: orgID, orgID.
const involvedCaseCondition = `(
	? IN (c.sender_org_id, c.owner_org_id)
	OR EXISTS (
		SELECT 1 FROM case_recipients vr
		WHERE vr.case_id = c.id AND vr.org_id = ? AND c.status <> 'draft'
	)
)`

// visibleCaseCondition is the read-visibility fragment:
// involvedCaseCondition, or the user watches the case (C-09).
// Arguments: orgID, orgID, userID.
const visibleCaseCondition = `(
	? IN (c.sender_org_id, c.owner_org_id)
	OR EXISTS (
		SELECT 1 FROM case_recipients vr
		WHERE vr.case_id = c.id AND vr.org_id = ? AND c.status <> 'draft'
	)
	OR EXISTS (
		SELECT 1 FROM case_watchers vw
		WHERE vw.case_id = c.id AND vw.user_id = ?
	)
)`

// The set forms of the two fragments above, for queries that
// return many cases (the case list and board, the dashboard
// sections, periodic prompts). The per-case form asks every case
// in the ledger whether this unit is on it, so at 20,000 cases a
// dashboard ran that scan once per section and a deadline
// afternoon of sixty users queued behind it (the load test in
// internal/web/load_deadline_test.go). These start from the
// unit's own rows instead — sender, consolidating unit,
// recipients, watchers, each an indexed leg — and the set is
// exactly the per-case fragment's, drafts included: a recipient
// leg joins back only to keep a draft's recipients out. A query
// already narrowed to one case or one series keeps the per-case
// form, which is two index lookups there and would only be slowed
// by building the whole set.
// Arguments: orgID, orgID, orgID.
const involvedCaseSetCondition = `(c.id IN (
	SELECT id FROM cases WHERE sender_org_id = ?
	UNION SELECT id FROM cases WHERE owner_org_id = ?
	UNION SELECT vr.case_id FROM case_recipients vr
		JOIN cases vc ON vc.id = vr.case_id
		WHERE vr.org_id = ? AND vc.status <> 'draft'
))`

// visibleCaseSetCondition is involvedCaseSetCondition plus the
// cases the user watches. Arguments: orgID, orgID, orgID, userID.
const visibleCaseSetCondition = `(c.id IN (
	SELECT id FROM cases WHERE sender_org_id = ?
	UNION SELECT id FROM cases WHERE owner_org_id = ?
	UNION SELECT vr.case_id FROM case_recipients vr
		JOIN cases vc ON vc.id = vr.case_id
		WHERE vr.org_id = ? AND vc.status <> 'draft'
	UNION SELECT case_id FROM case_watchers WHERE user_id = ?
))`

// CaseVisibleTo reports whether the case exists and is visible to
// the given user (organization involvement or watcher, C-09).
func (s *Store) CaseVisibleTo(caseID, orgID, userID int64) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM cases c WHERE c.id = ? AND `+visibleCaseCondition,
		caseID, orgID, orgID, userID).Scan(&n)
	return n > 0, err
}

// GetCaseVisible is GetCase with the read-visibility predicate
// applied: it returns ErrNotFound both when the case does not exist
// and when it is not visible to the user, so callers cannot
// distinguish the two. Use it for read paths (detail, aggregation,
// exports).
func (s *Store) GetCaseVisible(id, orgID, userID int64) (model.Case, error) {
	return scanCase(s.db.QueryRow(caseSelect+` WHERE c.id = ? AND `+visibleCaseCondition,
		id, orgID, orgID, userID))
}

// GetCaseInvolved is GetCase with the organization-only predicate:
// watcher access does NOT satisfy it. Use it for write paths so a
// watcher who is not involved through their organization gets the
// same 404 as for a nonexistent case.
func (s *Store) GetCaseInvolved(id, orgID int64) (model.Case, error) {
	return scanCase(s.db.QueryRow(caseSelect+` WHERE c.id = ? AND `+involvedCaseCondition,
		id, orgID, orgID))
}

// Parent units deliberately gain no implicit access: a 部 does not
// see every 課 case merely through the hierarchy. Add a watcher when
// broader visibility is intended.

// GetCaseVisibleByUID resolves one whole case UID inside the
// user's read visibility. The in-app UID and — only while the
// series root is invisible to this user — the masked UID an export
// prints are accepted, exactly as keyword search accepts them
// (filters.go); the match here is whole-UID, never partial, because
// a quick-record or bulk row must name one case, not search.
// A malformed, nonexistent and invisible UID all return the same
// not-found error: the code is not an oracle.
func (s *Store) GetCaseVisibleByUID(uid string, orgID, userID int64) (model.Case, error) {
	return getCaseVisibleByUIDQ(s.db, uid, orgID, userID)
}

func getCaseVisibleByUIDQ(q querier, uid string, orgID, userID int64) (model.Case, error) {
	uid = strings.TrimSpace(uid)
	if !model.ValidCaseUID(uid) {
		return model.Case{}, sql.ErrNoRows
	}
	// LIKE with the literal escaped is SQLite's ASCII
	// case-insensitive equality, the same folding search uses.
	exact := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(uid)
	return scanCase(q.QueryRow(caseSelect+` WHERE `+visibleCaseCondition+
		` AND (`+caseUIDExpr+` LIKE ? ESCAPE '\' OR `+maskedCaseUIDCondition+`)`,
		orgID, orgID, userID, exact, orgID, orgID, userID, exact))
}
