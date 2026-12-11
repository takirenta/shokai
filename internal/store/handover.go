package store

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"shokai/internal/model"
)

// People change, work transfers （引き継ぎ）.
//
// Over years of use the ledger dies when its people freeze: the case
// owner transferred away in April still owns every open case in
// December, and nobody can see what a departing person was holding.
// This file is the store side of the countermeasures — changing a
// case owner at any stage, the handover lists, bulk transfer of a
// person's open owned cases, and the watcher inventory shown when an
// administrator changes a user's unit.
//
// Scope rule, shared by everything here: a handover is always about
// ONE internal unit — the cases that unit consolidates
// (owner_org_id) and the recipient rows addressed to that unit. The
// web layer passes the viewer's own unit for everyone, administrators
// included, because case visibility is organization-bound even for
// 管理者 (see visibility.go). A case in these lists is therefore
// always a case the viewer's unit is involved in; nothing here can
// surface a case the viewer could not open. A person who moved away
// appears only through the cases of this unit they still hold —
// their work in their new unit is that unit's handover, not this one.
//
// No schema is added. History is the existing audit log: an entry
// recorded against the case shows up in the case's activity stream,
// which is where a successor looks first.

// ErrInvalidPerson reports a person who may not hold the work: not in
// the unit, disabled, a viewer, or nonexistent.
var ErrInvalidPerson = errors.New("person may not be assigned this work")

// ErrTransferChanged reports that the set of cases to transfer no
// longer matches the count the user confirmed.
var ErrTransferChanged = errors.New("cases to transfer changed since confirmation")

// ownerOrgExpr is the consolidating unit of a case row aliased c,
// with the same legacy fallback the web layer uses (owner_org_id is
// backfilled by migration 0013, but a NULL must not orphan a case).
const ownerOrgExpr = `COALESCE(NULLIF(c.owner_org_id, 0), c.sender_org_id)`

// workerRoles are the stored roles that do work. Viewer is read-only
// and is never a valid owner or assignee.
const workerRoles = `('admin','staff','sender','responder','member')`

// ListEnabledWorkers returns every user who may currently hold work:
// enabled, in an internal unit, in a working role. Unlike ListUsers
// it never offers a disabled account as a candidate.
func (s *Store) ListEnabledWorkers() ([]model.User, error) {
	rows, err := s.db.Query(`
		SELECT u.id, u.org_id, u.name, u.email, u.role, u.created_at
		FROM users u
		JOIN organizations o ON o.id = u.org_id AND o.kind = 'internal'
		WHERE u.disabled = 0 AND u.role IN ` + workerRoles + `
		ORDER BY u.org_id, u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.User
	for rows.Next() {
		var u model.User
		var created string
		if err := rows.Scan(&u.ID, &u.OrgID, &u.Name, &u.Email, &u.Role, &created); err != nil {
			return nil, err
		}
		u.CreatedAt = ParseTime(created)
		out = append(out, u)
	}
	return out, rows.Err()
}

// eligibleWorker loads userID when they may hold work for orgID —
// enabled, currently in that internal unit, in a working role.
// Anything else is ErrInvalidPerson.
func eligibleWorker(q interface {
	QueryRow(string, ...any) *sql.Row
}, userID, orgID int64) (model.User, error) {
	var u model.User
	err := q.QueryRow(`
		SELECT u.id, u.org_id, u.name, u.email, u.role
		FROM users u
		JOIN organizations o ON o.id = u.org_id AND o.kind = 'internal'
		WHERE u.id = ? AND u.org_id = ? AND u.disabled = 0 AND u.role IN `+workerRoles,
		userID, orgID).Scan(&u.ID, &u.OrgID, &u.Name, &u.Email, &u.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrInvalidPerson
	}
	return u, err
}

// EligibleWorker is eligibleWorker for the web layer (recipient
// assignees, transfer targets).
func (s *Store) EligibleWorker(userID, orgID int64) (model.User, error) {
	return eligibleWorker(s.db, userID, orgID)
}

// SetCaseOwner changes a case's owner （案件担当者）, at any stage of
// the case — draft, issued, closed alike, because a transfer does
// not wait for the ledger's convenience and a closed case still
// needs a living contact when someone asks about it next year.
// userID 0 clears the owner (the handover list flags the case as
// 未指定 until someone takes it). A named owner must be an enabled
// worker of the consolidating unit. Authority — who may ask — is the
// web layer's check; the audit entry is the caller's, as elsewhere.
func (s *Store) SetCaseOwner(caseID, userID int64) error {
	if err := s.ensureCaseWritable(caseID); err != nil {
		return err
	}
	var unitID int64
	err := s.db.QueryRow(`SELECT `+ownerOrgExpr+` FROM cases c WHERE c.id = ?`, caseID).Scan(&unitID)
	if err != nil {
		return err
	}
	var v any
	if userID > 0 {
		if _, err := eligibleWorker(s.db, userID, unitID); err != nil {
			return err
		}
		v = userID
	}
	_, err = s.db.Exec(`UPDATE cases SET owner_user_id = ?, updated_at = ? WHERE id = ? AND COALESCE(archived_at,'') = ''`,
		v, Now(), caseID)
	return err
}

// --- Handover lists ------------------------------------------------------

// HandoverItem is one row of a handover list: an open case the unit
// consolidates (Role "owner") or an open recipient row addressed to
// the unit (Role "assignee"). Problem is "" when the person holding
// it is an enabled worker of the unit, and otherwise says why the
// row needs attention （未指定 / 無効化 / 別の部署 / 閲覧者）.
type HandoverItem struct {
	Case    model.Case
	Role    string // "owner" or "assignee"
	Problem string
	Overdue bool

	// Recipient row, for Role "assignee" only.
	RecipientID     int64
	RecipientStatus string

	PersonID   int64 // owner or assignee; 0 = unassigned
	PersonName string
}

// RoleLabel is the Japanese label of the item's role.
func (it HandoverItem) RoleLabel() string {
	if it.Role == "assignee" {
		return "担当先"
	}
	return "取りまとめ担当"
}

// StatusLabel is the case status label.
func (it HandoverItem) StatusLabel() string {
	return model.CaseStatusLabel(it.Case.Direction, it.Case.Status)
}

// RecipientStatusLabel is the recipient-row status label ("" for
// owned rows).
func (it HandoverItem) RecipientStatusLabel() string {
	if it.RecipientStatus == "" {
		return ""
	}
	return model.RecipientStatusLabel(it.RecipientStatus)
}

// DraftPeriodic reports a periodic case still in draft — next
// editions nobody has issued are exactly what falls out of a
// handover done from memory.
func (it HandoverItem) DraftPeriodic() bool {
	return it.Role == "owner" && it.Case.Status == model.CaseDraft && it.Case.IsPeriodicCase()
}

// Handover is the full set of lists for one unit, optionally narrowed
// to one person. Overdue, DraftPeriodic and Problems are views over
// Owned+Assigned, not extra queries, so the sections can never
// disagree with the main lists.
type Handover struct {
	Owned    []HandoverItem
	Assigned []HandoverItem
}

// All returns owned then assigned rows, each already in deadline
// order.
func (h Handover) All() []HandoverItem {
	out := make([]HandoverItem, 0, len(h.Owned)+len(h.Assigned))
	out = append(out, h.Owned...)
	return append(out, h.Assigned...)
}

// Overdue returns the rows whose effective deadline has passed. An
// assigned row already answered or in review is not overdue work —
// the ball is with the consolidating unit — so the flag is set that
// way when the lists are built.
func (h Handover) Overdue() []HandoverItem {
	return filterItems(h.All(), func(it HandoverItem) bool { return it.Overdue })
}

// DraftPeriodic returns the unit's periodic cases still in draft.
func (h Handover) DraftPeriodic() []HandoverItem {
	return filterItems(h.Owned, func(it HandoverItem) bool { return it.DraftPeriodic() })
}

// Problems returns the rows whose owner or assignee is missing,
// disabled, no longer in the unit, or a viewer.
func (h Handover) Problems() []HandoverItem {
	return filterItems(h.All(), func(it HandoverItem) bool { return it.Problem != "" })
}

func filterItems(items []HandoverItem, keep func(HandoverItem) bool) []HandoverItem {
	var out []HandoverItem
	for _, it := range items {
		if keep(it) {
			out = append(out, it)
		}
	}
	return out
}

// personProblem says why userID may not quietly keep holding work
// for unitID, or "" when they may.
func personProblem(people map[int64]model.User, userID, unitID int64) string {
	if userID == 0 {
		return "担当者未指定"
	}
	u, ok := people[userID]
	if !ok {
		return "利用者が見つかりません"
	}
	var reasons []string
	if u.Disabled {
		reasons = append(reasons, "無効化された利用者")
	}
	if u.OrgID != unitID {
		reasons = append(reasons, "別の部署の利用者")
	}
	if model.EffectiveRole(u.Role) == model.RoleViewer {
		reasons = append(reasons, "閲覧者（作業できません）")
	}
	return strings.Join(reasons, "・")
}

// usersByID loads the basic person facts (unit, name, role, disabled)
// the handover lists judge owners and assignees by. No password hash,
// as in the plain user queries.
func (s *Store) usersByID() (map[int64]model.User, error) { return usersByIDQ(s.db) }

func usersByIDQ(q querier) (map[int64]model.User, error) {
	rows, err := q.Query(`SELECT id, org_id, name, email, role, disabled FROM users`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]model.User{}
	for rows.Next() {
		var u model.User
		var disabled int
		if err := rows.Scan(&u.ID, &u.OrgID, &u.Name, &u.Email, &u.Role, &disabled); err != nil {
			return nil, err
		}
		u.Disabled = disabled != 0
		out[u.ID] = u
	}
	return out, rows.Err()
}

// HandoverLists builds the handover for one unit. personID 0 is the
// whole unit; otherwise only the rows that person holds in this unit
// (the person may since have moved away or been disabled — that is
// the point). today is an ISO date; overdue means the effective
// deadline (internal deadline for external incoming, as on the
// dashboard) is before it.
//
// Open means: the case is not terminal （締切・完了 / 提出済 / 中止・無効）, and
// for assigned rows also not a draft (not issued yet — the recipient
// owes nothing) and the row itself not resolved （完了・該当なし・対象外）. An answered row stays
// listed: it can still be returned, and a successor should know it
// exists.
func (s *Store) HandoverLists(unitID, personID int64, today string) (Handover, error) {
	var h Handover
	people, err := s.usersByID()
	if err != nil {
		return h, err
	}

	q := caseSelect + ` WHERE ` + ownerOrgExpr + ` = ? AND c.archived_at IS NULL AND c.status NOT IN ` + terminalCaseStatuses
	args := []any{unitID}
	if personID > 0 {
		q += ` AND c.owner_user_id = ?`
		args = append(args, personID)
	}
	owned, err := s.queryCases(q, args...)
	if err != nil {
		return h, err
	}
	for _, c := range owned {
		it := HandoverItem{Case: c, Role: "owner", PersonID: c.OwnerUserID,
			PersonName: people[c.OwnerUserID].Name,
			Problem:    personProblem(people, c.OwnerUserID, unitID)}
		it.Overdue = deadlinePassed(c, today)
		h.Owned = append(h.Owned, it)
	}

	// Recipient rows addressed to the unit, then their cases.
	rq := recipientSelect + `
		JOIN cases c ON c.id = r.case_id
		WHERE r.org_id = ? AND c.archived_at IS NULL AND c.status NOT IN ` + terminalCaseStatuses + `
		  AND c.status <> 'draft' AND r.status NOT IN ` + resolvedRecipientStatuses
	rargs := []any{unitID}
	if personID > 0 {
		rq += ` AND r.assigned_user_id = ?`
		rargs = append(rargs, personID)
	}
	rows, err := s.db.Query(rq, rargs...)
	if err != nil {
		return h, err
	}
	var recs []model.Recipient
	for rows.Next() {
		rec, err := scanRecipient(rows)
		if err != nil {
			rows.Close()
			return h, err
		}
		recs = append(recs, rec)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return h, err
	}
	rows.Close() // one SQLite connection: finish rows before the case query

	if len(recs) > 0 {
		cases, err := s.queryCases(caseSelect+`
			WHERE EXISTS (SELECT 1 FROM case_recipients r
			              WHERE r.case_id = c.id AND r.org_id = ?)`, unitID)
		if err != nil {
			return h, err
		}
		byID := map[int64]model.Case{}
		for _, c := range cases {
			byID[c.ID] = c
		}
		for _, rec := range recs {
			c, ok := byID[rec.CaseID]
			if !ok {
				continue
			}
			it := HandoverItem{Case: c, Role: "assignee", RecipientID: rec.ID,
				RecipientStatus: rec.Status, PersonID: rec.AssignedUserID,
				PersonName: people[rec.AssignedUserID].Name,
				Problem:    personProblem(people, rec.AssignedUserID, unitID)}
			// Answered / in-review rows are waiting on the
			// consolidating unit, not overdue here.
			it.Overdue = deadlinePassed(c, today) &&
				rec.Status != model.RecipientAnswered && rec.Status != model.RecipientReviewing
			h.Assigned = append(h.Assigned, it)
		}
	}
	sortHandover(h.Owned)
	sortHandover(h.Assigned)
	return h, nil
}

func deadlinePassed(c model.Case, today string) bool {
	d := c.EffectiveDeadline()
	return d != "" && today != "" && d < today
}

// sortHandover orders by effective deadline (no deadline last), then
// case ID — a plain work list, never a ranking of people.
func sortHandover(items []HandoverItem) {
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i].Case.EffectiveDeadline(), items[j].Case.EffectiveDeadline()
		if (a == "") != (b == "") {
			return b == ""
		}
		if a != b {
			return a < b
		}
		return items[i].Case.ID < items[j].Case.ID
	})
}

func (s *Store) queryCases(q string, args ...any) ([]model.Case, error) {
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
		out = append(out, c)
	}
	return out, rows.Err()
}

// HandoverPerson is one selectable person of a unit's handover: a
// current member (disabled included — a disabled account may still
// hold everything), or a former holder who is no longer in the unit
// but still owns open cases of it or is assigned its recipient rows.
type HandoverPerson struct {
	model.User
	OrgName string
	InUnit  bool
}

// HandoverPeople lists the people a unit's handover can be about.
// Only names and units are exposed, and a former holder appears
// solely because this unit's own open work still names them.
func (s *Store) HandoverPeople(unitID int64) ([]HandoverPerson, error) {
	rows, err := s.db.Query(`
		SELECT u.id, u.org_id, u.name, u.email, u.role, u.disabled,
		       COALESCE(NULLIF(o.path,''), o.name, '')
		FROM users u
		LEFT JOIN organizations o ON o.id = u.org_id
		WHERE u.org_id = ?
		   OR EXISTS (SELECT 1 FROM cases c
		              WHERE `+ownerOrgExpr+` = ? AND c.owner_user_id = u.id
		                AND c.archived_at IS NULL AND c.status NOT IN `+terminalCaseStatuses+`)
		   OR EXISTS (SELECT 1 FROM case_recipients r
		              JOIN cases c ON c.id = r.case_id
		              WHERE r.org_id = ? AND r.assigned_user_id = u.id
		                AND c.archived_at IS NULL AND c.status NOT IN `+terminalCaseStatuses+`
		                AND c.status <> 'draft' AND r.status NOT IN `+resolvedRecipientStatuses+`)
		ORDER BY (u.org_id = ?) DESC, u.id`, unitID, unitID, unitID, unitID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HandoverPerson
	for rows.Next() {
		var p HandoverPerson
		var disabled int
		if err := rows.Scan(&p.ID, &p.OrgID, &p.Name, &p.Email, &p.Role, &disabled, &p.OrgName); err != nil {
			return nil, err
		}
		p.Disabled = disabled != 0
		p.InUnit = p.OrgID == unitID
		out = append(out, p)
	}
	return out, rows.Err()
}

// OpenOwnedCases returns the open cases of the unit that personID
// owns — exactly what a bulk transfer would move, so the
// confirmation screen and the transfer itself read the same set.
func (s *Store) OpenOwnedCases(unitID, personID int64) ([]model.Case, error) {
	cases, err := s.queryCases(caseSelect+`
		WHERE `+ownerOrgExpr+` = ? AND c.owner_user_id = ?
		  AND c.archived_at IS NULL AND c.status NOT IN `+terminalCaseStatuses, unitID, personID)
	if err != nil {
		return nil, err
	}
	items := make([]HandoverItem, len(cases))
	for i, c := range cases {
		items[i] = HandoverItem{Case: c}
	}
	sortHandover(items)
	for i, it := range items {
		cases[i] = it.Case
	}
	return cases, nil
}

// TransferOpenOwnedCases moves every open case of the unit owned by
// fromID to toID, in one transaction, with one audit entry per case
// (the successor sees the change in each case's activity stream).
// Closed and answered cases stay with their historical owner.
// Recipient-row assignments are deliberately not moved: the rows a
// person answers are visible in the handover list and are reassigned
// case by case, because who answers what is rarely one decision.
//
// toID must be an enabled worker of the unit. expected is the count
// the user confirmed; when it is >= 0 and the set has changed since
// (a case closed, a new one arrived), nothing moves and
// ErrTransferChanged asks for a fresh look. The returned cases are
// the ones moved, for notification.
func (s *Store) TransferOpenOwnedCases(unitID, fromID, toID, actorID int64, expected int) ([]model.Case, error) {
	if fromID == toID {
		return nil, ErrInvalidPerson
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	to, err := eligibleWorker(tx, toID, unitID)
	if err != nil {
		return nil, err
	}
	var fromName string
	if err := tx.QueryRow(`SELECT name FROM users WHERE id = ?`, fromID).Scan(&fromName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrInvalidPerson
		}
		return nil, err
	}
	rows, err := tx.Query(caseSelect+`
		WHERE `+ownerOrgExpr+` = ? AND c.owner_user_id = ?
		  AND c.archived_at IS NULL AND c.status NOT IN `+terminalCaseStatuses+`
		ORDER BY c.id`, unitID, fromID)
	if err != nil {
		return nil, err
	}
	var cases []model.Case
	for rows.Next() {
		c, err := scanCase(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		cases = append(cases, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if expected >= 0 && len(cases) != expected {
		return nil, ErrTransferChanged
	}
	var actor any
	if actorID > 0 {
		actor = actorID
	}
	for _, c := range cases {
		if _, err := tx.Exec(`UPDATE cases SET owner_user_id = ?, updated_at = ? WHERE id = ?`,
			toID, Now(), c.ID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`INSERT INTO audit_log (actor_user_id, action, entity_type, entity_id, detail, source_ip)
			VALUES (?, 'case.owner_change', 'case', ?, ?, ?)`, actor, c.ID,
			fmt.Sprintf("引き継ぎで案件担当者を変更：%s→%s", fromName, to.Name), s.sourceIP); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return cases, nil
}

// --- Watchers when a user changes unit -----------------------------------

// UserWatcherSummary inventories the cases a user watches, split by
// what the viewer may see. An administrator manages accounts
// globally but reads cases only inside their own unit's visibility
// (visibility.go), so cases outside it are reported as a count
// alone — no title, no UID, no existence beyond the number the
// administrator needs to decide keep-or-remove.
func (s *Store) UserWatcherSummary(userID, viewerOrgID, viewerUserID int64) (visible []model.Case, hidden int, err error) {
	visible, err = s.queryCases(caseSelect+`
		WHERE EXISTS (SELECT 1 FROM case_watchers w WHERE w.case_id = c.id AND w.user_id = ?)
		  AND `+visibleCaseCondition+`
		ORDER BY c.id`, userID, viewerOrgID, viewerOrgID, viewerUserID)
	if err != nil {
		return nil, 0, err
	}
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM case_watchers WHERE user_id = ?`, userID).Scan(&total); err != nil {
		return nil, 0, err
	}
	return visible, total - len(visible), nil
}

// UpdateUserProfileWatchers is UpdateUserProfile plus, when
// removeWatchers is set, dropping every watcher registration of the
// user in the same transaction — a unit change and its watcher
// decision land together or not at all. It returns the case IDs the
// user was removed from, for per-case audit entries. Keeping the
// watchers is the caller's explicit alternative, never a silent
// side effect either way.
func (s *Store) UpdateUserProfileWatchers(userID, orgID int64, name, email, role string, removeWatchers bool) ([]int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE users SET org_id = ?, name = ?, email = ?, role = ? WHERE id = ?`,
		orgID, name, email, role, userID); err != nil {
		return nil, err
	}
	var removed []int64
	if removeWatchers {
		rows, err := tx.Query(`SELECT case_id FROM case_watchers WHERE user_id = ? ORDER BY case_id`, userID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			removed = append(removed, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		if _, err := tx.Exec(`DELETE FROM case_watchers WHERE user_id = ?`, userID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return removed, nil
}
