package store

import "shokai/internal/model"

// Organization-level access control (requirements U-03, NF-14).
//
// A user may see a case only when their organization is involved in
// it: the case's sender organization is the user's organization, or
// the user's organization is one of the case's recipients. This one
// predicate covers both directions — for an incoming case the sender
// is the external organization and the user's organization appears
// as the (sole) recipient.
//
// The 管理者 role follows the same rule. Architecture §3.2 makes the
// organization the top-level separation unit and states that answer
// data is readable only by the answering organization and the
// sending organization; its "全案件の閲覧" for 管理者 is read as
// "all cases of the administrator's own organization" (i.e. not
// limited to personally owned/assigned cases), not as a global
// see-everything scope. U-03 likewise has no administrator exception.
//
// Watchers （関係者， C-09) are NOT part of the predicate yet: the
// schema has no watchers storage (requirements.md records
// watcher_ids as a planned field only). When the watchers feature
// lands, extend visibleCaseCondition with the watcher clause — this
// fragment is the single place to change.
//
// Every user-facing read/write path must go through the scoped
// queries built on this fragment (ListCases, GetCaseVisible) so an
// invisible case is indistinguishable from a nonexistent one (the
// handlers answer 404).
const visibleCaseCondition = `(
	c.sender_org_id = ?
	OR EXISTS (
		SELECT 1 FROM case_recipients vr
		WHERE vr.case_id = c.id AND vr.org_id = ?
	)
)`

// CaseVisibleTo reports whether the case exists and is visible to
// the given organization under U-03.
func (s *Store) CaseVisibleTo(caseID, orgID int64) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM cases c WHERE c.id = ? AND `+visibleCaseCondition,
		caseID, orgID, orgID).Scan(&n)
	return n > 0, err
}

// GetCaseVisible is GetCase with the U-03 predicate applied: it
// returns ErrNotFound both when the case does not exist and when it
// is not visible to orgID, so callers cannot distinguish the two.
func (s *Store) GetCaseVisible(id, orgID int64) (model.Case, error) {
	return scanCase(s.db.QueryRow(caseSelect+` WHERE c.id = ? AND `+visibleCaseCondition,
		id, orgID, orgID))
}
