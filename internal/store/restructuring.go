package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"shokai/internal/model"
)

// Restructuring (migration 0020): deactivating an internal unit,
// optionally naming a successor, and formally transferring open
// work to it.
//
// The lines this file holds:
//
//   - History stays truthful. Terminal cases, resolved recipient
//     rows (完了・該当なし・対象外) and recipient rows of terminal
//     cases are never rewritten to look current. Only open cases
//     the unit consolidates and unresolved recipient rows of open
//     cases can move, and only in the categories an administrator
//     explicitly chose in the preview.
//   - A successor is not inherited visibility. The successor gains
//     exactly the open cases and rows transferred to it; the old
//     unit keeps a transferred case only through another real
//     relationship (a recipient row that stayed, a watcher the
//     administrator chose to keep). A closed case of an emptied
//     unit remains the orphaned-case path's business (accident.go),
//     with its own audit trail.
//   - Account administration is not case reading. The preview
//     carries counts, and for rows that cannot move only the UID,
//     kind, status and reason — the orphaned-case convention. No
//     title ever enters this struct, so no template can leak one.
//   - Conflicts are named, never merged. A successor already a
//     recipient of the case, or already its consolidating unit,
//     blocks that row; the administrator either fixes the case
//     first or explicitly leaves the blocked rows with the old
//     unit. Nothing is silently dropped or combined.
//   - One transaction, audit included, re-planned inside it and
//     refused when the preview went stale.

var (
	ErrInvalidSuccessor    = errors.New("successor is not an active internal unit outside the unit's subtree")
	ErrRestructuringStale  = errors.New("restructuring preview is stale")
	ErrRestructuringChoice = errors.New("restructuring choice missing or invalid")
)

func timeOrNil(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339)
}

// --- Former names --------------------------------------------------------

func recordOrganizationRename(q querier, actorID int64, old model.Organization, newName string) error {
	if old.Name == newName {
		return nil
	}
	var actor any
	if actorID > 0 {
		actor = actorID
	}
	_, err := q.Exec(`INSERT INTO organization_name_history
		(org_id, old_name, old_path, new_name, changed_by, changed_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		old.ID, old.Name, old.DisplayName(), newName, actor, Now())
	return err
}

const nameHistorySelect = `SELECT h.id, h.org_id, h.old_name, h.old_path, h.new_name,
 COALESCE(h.changed_by,0), COALESCE(u.name,''), h.changed_at
 FROM organization_name_history h LEFT JOIN users u ON u.id = h.changed_by`

func listNameHistoryQ(q querier, orgID int64) ([]model.OrganizationNameHistory, error) {
	query := nameHistorySelect
	var args []any
	if orgID > 0 {
		query += ` WHERE h.org_id = ?`
		args = append(args, orgID)
	}
	query += ` ORDER BY h.changed_at, h.id`
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.OrganizationNameHistory
	for rows.Next() {
		var h model.OrganizationNameHistory
		var changed string
		if err := rows.Scan(&h.ID, &h.OrgID, &h.OldName, &h.OldPath, &h.NewName,
			&h.ChangedBy, &h.ChangedByName, &changed); err != nil {
			return nil, err
		}
		h.ChangedAt = ParseTime(changed)
		out = append(out, h)
	}
	return out, rows.Err()
}

// ListOrganizationNameHistory returns one organization's former
// names, oldest first. Search hook: organization_name_history is
// indexed by org and by old_name, and old_path keeps the hierarchy
// as it read, so a later search joins this table on org_id and
// matches old_name / old_path — no display string is parsed.
func (s *Store) ListOrganizationNameHistory(orgID int64) ([]model.OrganizationNameHistory, error) {
	return listNameHistoryQ(s.db, orgID)
}

// OrganizationNameHistories returns every former name by org ID,
// for admin lists and exports.
func (s *Store) OrganizationNameHistories() (map[int64][]model.OrganizationNameHistory, error) {
	all, err := listNameHistoryQ(s.db, 0)
	if err != nil {
		return nil, err
	}
	out := map[int64][]model.OrganizationNameHistory{}
	for _, h := range all {
		out[h.OrgID] = append(out[h.OrgID], h)
	}
	return out, nil
}

// --- Preview -------------------------------------------------------------

// RestructuringOptions is what a person decided. Categories are
// separate because they are separate decisions: people may move
// while a case is wound down where it is, and the reverse.
type RestructuringOptions struct {
	SuccessorID         int64
	TransferUsers       bool   // enabled accounts only; disabled stay as history
	TransferOwned       bool   // open cases the unit consolidates (sender follows, see below)
	TransferRecipients  bool   // unresolved recipient rows of open cases
	WatcherAction       string // "keep" / "remove", required when transferred users watch cases
	ChildMode           string // "keep" / "successor" / "parent" (direct children)
	LeaveBlocked        bool   // explicitly leave blocked rows with the old unit
	ExpectedFingerprint string
}

// RestructuringBlocked is one row that cannot move: UID, kind,
// status and reason only, never a title.
type RestructuringBlocked struct {
	UID       string
	Kind      string
	Direction string
	Status    string
	Role      string // 取りまとめ / 担当先 / 発出元のみ
	Reason    string
}

type restructuringCase struct {
	ID, SenderID, OwnerID, OwnerUserID int64
	Kind, Direction, Status, UID       string
	Blocked                            string
}

type restructuringRow struct {
	RecipientID, CaseID, AssignedID, SenderID, OwnerID int64
	Kind, Direction, Status, RowStatus, UID            string
	Blocked                                            string
}

// RestructuringPreview is the whole decision on one screen: counts
// for every category, what stays as history, and what is blocked.
type RestructuringPreview struct {
	Unit      model.Organization
	Successor *model.Organization
	Options   RestructuringOptions

	EnabledUsers, DisabledUsers, WatcherCount int
	OpenOwned, OwnedBlocked                   int
	OpenSenderOnly                            int // legacy sender != owner; always blocked, named below
	OpenRecipients, RecipientsBlocked         int
	TerminalOwned, PastRecipientRows          int // history; never moved
	Children                                  []model.Organization
	Blocked                                   []RestructuringBlocked

	owned      []restructuringCase
	senderOnly []restructuringCase
	rows       []restructuringRow
	userIDs    []int64
}

func (p RestructuringPreview) Fingerprint() string {
	// Bind the choices and the exact rows, not just the counts: a
	// case that closed and another that arrived is a new preview.
	opts := p.Options
	opts.ExpectedFingerprint = ""
	opts.LeaveBlocked = false // decided on the confirmation itself
	return planFingerprint(struct {
		Unit, Successor any
		Options         RestructuringOptions
		Counts          []int
		Children        []model.Organization
		Blocked         []RestructuringBlocked
		Owned, Sender   []restructuringCase
		Rows            []restructuringRow
		Users           []int64
	}{p.Unit, p.Successor, opts,
		[]int{p.EnabledUsers, p.DisabledUsers, p.WatcherCount, p.TerminalOwned, p.PastRecipientRows},
		p.Children, p.Blocked, p.owned, p.senderOnly, p.rows, p.userIDs})
}

// SelectedBlocked counts blocked rows in the categories chosen.
func (p RestructuringPreview) SelectedBlocked() int {
	n := 0
	if p.Options.TransferOwned {
		n += p.OwnedBlocked + p.OpenSenderOnly
	}
	if p.Options.TransferRecipients {
		n += p.RecipientsBlocked
	}
	return n
}

// validSuccessor: an active internal unit, not the unit itself and
// not inside its subtree (a successor under the abolished unit, or
// one of the children being reparented, is a cycle wearing a new
// name). An ancestor is fine: a section folded into its department
// is the ordinary case.
func validSuccessor(orgs map[int64]model.Organization, unit, successor model.Organization) bool {
	if successor.ID == unit.ID || successor.Kind != model.OrgKindInternal || !successor.Active {
		return false
	}
	for id, depth := successor.ParentID, 0; id != 0; depth++ {
		if id == unit.ID || depth > 100 {
			return false
		}
		parent, ok := orgs[id]
		if !ok {
			return false
		}
		id = parent.ParentID
	}
	return true
}

// SuccessorCandidates lists the units that may succeed unitID.
func (s *Store) SuccessorCandidates(unitID int64) ([]model.Organization, error) {
	all, err := s.ListOrganizations()
	if err != nil {
		return nil, err
	}
	byID := map[int64]model.Organization{}
	for _, o := range all {
		byID[o.ID] = o
	}
	unit, ok := byID[unitID]
	if !ok {
		return nil, sql.ErrNoRows
	}
	var out []model.Organization
	for _, o := range all {
		if validSuccessor(byID, unit, o) {
			out = append(out, o)
		}
	}
	return out, nil
}

func (s *Store) PreviewRestructuring(unitID int64, opts RestructuringOptions) (RestructuringPreview, error) {
	return previewRestructuringQ(s.db, unitID, opts)
}

func previewRestructuringQ(q querier, unitID int64, opts RestructuringOptions) (RestructuringPreview, error) {
	if opts.ChildMode == "" {
		opts.ChildMode = "keep"
	}
	p := RestructuringPreview{Options: opts}
	all, err := listOrganizationsRaw(q)
	if err != nil {
		return p, err
	}
	orgs := map[int64]model.Organization{}
	for _, o := range all {
		orgs[o.ID] = o
		if o.ParentID == unitID && o.Kind == model.OrgKindInternal {
			p.Children = append(p.Children, o)
		}
	}
	unit, ok := orgs[unitID]
	if !ok {
		return p, sql.ErrNoRows
	}
	if unit.Kind != model.OrgKindInternal {
		return p, ErrInvalidOrganization
	}
	p.Unit = unit
	if opts.SuccessorID > 0 {
		su, ok := orgs[opts.SuccessorID]
		if !ok || !validSuccessor(orgs, unit, su) {
			return p, ErrInvalidSuccessor
		}
		p.Successor = &su
	}

	rows, err := q.Query(`SELECT id, disabled FROM users WHERE org_id = ? ORDER BY id`, unitID)
	if err != nil {
		return p, err
	}
	for rows.Next() {
		var id int64
		var disabled int
		if err := rows.Scan(&id, &disabled); err != nil {
			rows.Close()
			return p, err
		}
		if disabled != 0 {
			p.DisabledUsers++
		} else {
			p.EnabledUsers++
			p.userIDs = append(p.userIDs, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return p, err
	}
	if err := q.QueryRow(`SELECT COUNT(*) FROM case_watchers w JOIN users u ON u.id = w.user_id
		WHERE u.org_id = ? AND u.disabled = 0`, unitID).Scan(&p.WatcherCount); err != nil {
		return p, err
	}
	if err := q.QueryRow(`SELECT COUNT(*) FROM cases c WHERE `+ownerOrgExpr+` = ?
		AND c.status IN `+terminalCaseStatuses, unitID).Scan(&p.TerminalOwned); err != nil {
		return p, err
	}
	if err := q.QueryRow(`SELECT COUNT(*) FROM case_recipients r JOIN cases c ON c.id = r.case_id
		WHERE r.org_id = ? AND (c.status IN `+terminalCaseStatuses+`
		  OR r.status IN `+resolvedRecipientStatuses+`)`, unitID).Scan(&p.PastRecipientRows); err != nil {
		return p, err
	}

	// Recipient org IDs per case, for conflict checks. IDs only.
	recipientsOf := map[int64]map[int64]bool{}
	rrows, err := q.Query(`SELECT case_id, org_id FROM case_recipients WHERE case_id IN
		(SELECT id FROM cases c WHERE c.status NOT IN ` + terminalCaseStatuses + `)`)
	if err != nil {
		return p, err
	}
	for rrows.Next() {
		var cid, oid int64
		if err := rrows.Scan(&cid, &oid); err != nil {
			rrows.Close()
			return p, err
		}
		if recipientsOf[cid] == nil {
			recipientsOf[cid] = map[int64]bool{}
		}
		recipientsOf[cid][oid] = true
	}
	rrows.Close()
	if err := rrows.Err(); err != nil {
		return p, err
	}

	scanCases := func(query string, args ...any) ([]restructuringCase, error) {
		crows, err := q.Query(query, args...)
		if err != nil {
			return nil, err
		}
		defer crows.Close()
		var out []restructuringCase
		for crows.Next() {
			var c restructuringCase
			var prev, series int64
			var periodic int
			var cadence string
			if err := crows.Scan(&c.ID, &c.Kind, &c.Direction, &c.Status, &c.SenderID, &c.OwnerID,
				&c.OwnerUserID, &prev, &series, &periodic, &cadence); err != nil {
				return nil, err
			}
			c.UID = model.Case{ID: c.ID, PreviousCaseID: prev, SeriesID: series,
				IsPeriodic: periodic != 0, Cadence: cadence}.UID()
			out = append(out, c)
		}
		return out, crows.Err()
	}
	const caseCols = `SELECT c.id, c.kind, c.direction, c.status, c.sender_org_id, ` + ownerOrgExpr + `,
		COALESCE(c.owner_user_id,0), COALESCE(c.previous_case_id,0), COALESCE(c.series_id,0), c.is_periodic, c.cadence
		FROM cases c WHERE c.status NOT IN ` + terminalCaseStatuses
	if p.owned, err = scanCases(caseCols+` AND `+ownerOrgExpr+` = ? ORDER BY c.id`, unitID); err != nil {
		return p, err
	}
	if p.senderOnly, err = scanCases(caseCols+` AND c.sender_org_id = ? AND `+ownerOrgExpr+` <> ? ORDER BY c.id`, unitID, unitID); err != nil {
		return p, err
	}

	wrows, err := q.Query(`SELECT r.id, r.case_id, COALESCE(r.assigned_user_id,0), r.status,
		c.kind, c.direction, c.status, c.sender_org_id, `+ownerOrgExpr+`,
		COALESCE(c.previous_case_id,0), COALESCE(c.series_id,0), c.is_periodic, c.cadence
		FROM case_recipients r JOIN cases c ON c.id = r.case_id
		WHERE r.org_id = ? AND c.status NOT IN `+terminalCaseStatuses+`
		  AND r.status NOT IN `+resolvedRecipientStatuses+` ORDER BY r.id`, unitID)
	if err != nil {
		return p, err
	}
	for wrows.Next() {
		var r restructuringRow
		var prev, series int64
		var periodic int
		var cadence string
		if err := wrows.Scan(&r.RecipientID, &r.CaseID, &r.AssignedID, &r.RowStatus,
			&r.Kind, &r.Direction, &r.Status, &r.SenderID, &r.OwnerID,
			&prev, &series, &periodic, &cadence); err != nil {
			wrows.Close()
			return p, err
		}
		r.UID = model.Case{ID: r.CaseID, PreviousCaseID: prev, SeriesID: series,
			IsPeriodic: periodic != 0, Cadence: cadence}.UID()
		p.rows = append(p.rows, r)
	}
	wrows.Close()
	if err := wrows.Err(); err != nil {
		return p, err
	}

	p.OpenOwned, p.OpenSenderOnly, p.OpenRecipients = len(p.owned), len(p.senderOnly), len(p.rows)
	if p.Successor == nil {
		return p, nil // counts of what stays; nothing can be blocked or moved
	}
	su := p.Successor.ID
	for i := range p.owned {
		c := &p.owned[i]
		switch {
		case c.Kind != model.CaseKindExternalIncoming && c.SenderID != unitID:
			// The shapes say sender = owner here; a legacy row that
			// disagrees is named, not silently repaired by moving
			// a third unit's sender.
			c.Blocked = "発出元と取りまとめ部署が一致していない旧データのため、案件側で確認してください"
		case c.Kind != model.CaseKindExternalIncoming && recipientsOf[c.ID][su]:
			c.Blocked = "後継部署が既にこの案件の担当先です（担当先の行と統合はしません）"
		}
		if c.Blocked != "" {
			p.OwnedBlocked++
			p.Blocked = append(p.Blocked, RestructuringBlocked{c.UID, c.Kind, c.Direction, c.Status, "取りまとめ", c.Blocked})
		}
	}
	for i := range p.senderOnly {
		c := &p.senderOnly[i]
		c.Blocked = "発出元だけがこの部署で、取りまとめは別の部署の旧データです（移管は取りまとめ部署を基準にします）"
		p.Blocked = append(p.Blocked, RestructuringBlocked{c.UID, c.Kind, c.Direction, c.Status, "発出元のみ", c.Blocked})
	}
	for i := range p.rows {
		r := &p.rows[i]
		switch {
		case recipientsOf[r.CaseID][su]:
			r.Blocked = "後継部署が既にこの案件の担当先です（2つの行は統合しません）"
		case r.Kind != model.CaseKindExternalIncoming && (r.OwnerID == su || r.SenderID == su):
			r.Blocked = "後継部署がこの案件の取りまとめ部署です"
		case r.Kind != model.CaseKindExternalIncoming && (r.OwnerID == unitID || r.SenderID == unitID):
			r.Blocked = "自部署の案件に自部署が担当先として入っている旧データのため、案件側で確認してください"
		}
		if r.Blocked != "" {
			p.RecipientsBlocked++
			p.Blocked = append(p.Blocked, RestructuringBlocked{r.UID, r.Kind, r.Direction, r.Status, "担当先", r.Blocked})
		}
	}
	return p, nil
}

// --- Apply ---------------------------------------------------------------

// ApplyRestructuring deactivates the unit and performs exactly the
// previewed transfer, in one transaction.
//
// People on moved work: a case owner or row assignee stays only
// when they are an enabled worker of the successor after the user
// transfer (so transferring the people keeps their work named);
// otherwise the field is cleared rather than left pointing at an
// abolished unit, and the case history says so. Approver （記録のみ）
// is a record and is not touched. Watchers follow the explicit
// keep-or-remove decision every unit change requires; transferred
// users' sessions are invalidated, as on any unit change.
//
// Sender: for internal and legacy external-outgoing cases the shape is
// sender = consolidating unit, so both move; an external incoming
// case keeps its external sender forever.
func (s *Store) ApplyRestructuring(actorID, unitID int64, opts RestructuringOptions) (RestructuringPreview, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return RestructuringPreview{}, err
	}
	defer tx.Rollback()
	p, err := previewRestructuringQ(tx, unitID, opts)
	if err != nil {
		return p, err
	}
	if opts.ExpectedFingerprint != "" && p.Fingerprint() != opts.ExpectedFingerprint {
		return p, ErrRestructuringStale
	}
	switch opts.ChildMode {
	case "", "keep", "parent":
	case "successor":
		if p.Successor == nil {
			return p, ErrRestructuringChoice
		}
	default:
		return p, ErrRestructuringChoice
	}
	if p.Successor == nil && (opts.TransferUsers || opts.TransferOwned || opts.TransferRecipients) {
		return p, ErrRestructuringChoice
	}
	if opts.TransferUsers && p.WatcherCount > 0 &&
		opts.WatcherAction != "keep" && opts.WatcherAction != "remove" {
		return p, ErrRestructuringChoice
	}
	if p.SelectedBlocked() > 0 && !opts.LeaveBlocked {
		return p, ErrRestructuringChoice
	}

	now := Now()
	oldName := p.Unit.DisplayName()
	var movedUsers, removedWatchers, movedOwned, movedRows, clearedPeople int
	if p.Successor != nil {
		su := p.Successor.ID
		suName := p.Successor.DisplayName()
		if opts.TransferUsers {
			for _, uid := range p.userIDs {
				var name string
				if err := tx.QueryRow(`SELECT name FROM users WHERE id = ?`, uid).Scan(&name); err != nil {
					return p, err
				}
				if opts.WatcherAction == "remove" {
					removed, err := removeWatchersTx(tx, uid)
					if err != nil {
						return p, err
					}
					removedWatchers += len(removed)
					for _, caseID := range removed {
						if err := s.auditTx(tx, actorID, "case.watcher_remove", "case", caseID,
							fmt.Sprintf("%s の組織改編に伴う所属変更で関係者から外した", name)); err != nil {
							return p, err
						}
					}
				}
				if _, err := tx.Exec(`UPDATE users SET org_id = ? WHERE id = ?`, su, uid); err != nil {
					return p, err
				}
				if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, uid); err != nil {
					return p, err
				}
				movedUsers++
			}
		}
		// personOrNil keeps a named person only when they may hold
		// work for the successor now, inside this transaction.
		personOrNil := func(uid int64) (any, string) {
			if uid == 0 {
				return nil, "担当者未指定"
			}
			if u, err := eligibleWorker(tx, uid, su); err == nil {
				return uid, "担当者：" + u.Name
			}
			clearedPeople++
			return nil, "前担当者は後継部署の有効な担当者でないため未指定に戻した"
		}
		if opts.TransferOwned {
			for _, c := range p.owned {
				if c.Blocked != "" {
					continue
				}
				owner, note := personOrNil(c.OwnerUserID)
				if c.Kind == model.CaseKindExternalIncoming {
					_, err = tx.Exec(`UPDATE cases SET owner_org_id = ?, owner_user_id = ?, updated_at = ? WHERE id = ?`,
						su, owner, now, c.ID)
				} else {
					_, err = tx.Exec(`UPDATE cases SET owner_org_id = ?, sender_org_id = ?, owner_user_id = ?, updated_at = ? WHERE id = ?`,
						su, su, owner, now, c.ID)
				}
				if err != nil {
					return p, err
				}
				if err := s.auditTx(tx, actorID, "case.restructured", "case", c.ID,
					fmt.Sprintf("組織改編で取りまとめ部署を「%s」から後継部署「%s」へ移管（%s）", oldName, suName, note)); err != nil {
					return p, err
				}
				movedOwned++
			}
		}
		if opts.TransferRecipients {
			for _, r := range p.rows {
				if r.Blocked != "" {
					continue
				}
				assignee, note := personOrNil(r.AssignedID)
				if _, err := tx.Exec(`UPDATE case_recipients SET org_id = ?, assigned_user_id = ?, updated_at = ? WHERE id = ?`,
					su, assignee, now, r.RecipientID); err != nil {
					return p, err
				}
				if err := s.auditTx(tx, actorID, "case.restructured", "case", r.CaseID,
					fmt.Sprintf("組織改編で担当先を「%s」から後継部署「%s」へ移管（%s）", oldName, suName, note)); err != nil {
					return p, err
				}
				movedRows++
			}
		}
	}

	childNote := "子部署はそのまま"
	if len(p.Children) > 0 && opts.ChildMode != "" && opts.ChildMode != "keep" {
		var parent any
		if opts.ChildMode == "successor" {
			parent = p.Successor.ID
			childNote = fmt.Sprintf("子部署%d件を後継部署の下へ", len(p.Children))
		} else {
			if p.Unit.ParentID > 0 {
				parent = p.Unit.ParentID
			}
			childNote = fmt.Sprintf("子部署%d件を親部署の下へ（親がなければ最上位）", len(p.Children))
		}
		for _, c := range p.Children {
			if _, err := tx.Exec(`UPDATE organizations SET parent_id = ? WHERE id = ?`, parent, c.ID); err != nil {
				return p, err
			}
		}
	}

	var successor any
	if p.Successor != nil {
		successor = p.Successor.ID
	}
	deactivated := timeOrNil(p.Unit.DeactivatedAt)
	if p.Unit.Active || deactivated == nil {
		deactivated = now
	}
	if _, err := tx.Exec(`UPDATE organizations SET active = 0, successor_org_id = ?, deactivated_at = ? WHERE id = ?`,
		successor, deactivated, unitID); err != nil {
		return p, err
	}
	if err := refreshOrganizationPathsQ(tx); err != nil {
		return p, err
	}
	parts := []string{fmt.Sprintf("部署「%s」を廃止", oldName)}
	if p.Successor != nil {
		parts = append(parts, fmt.Sprintf("後継部署「%s」", p.Successor.DisplayName()))
	} else {
		parts = append(parts, "後継部署なし")
	}
	parts = append(parts,
		fmt.Sprintf("利用者%d件・取りまとめ案件%d件・担当先%d件を移管", movedUsers, movedOwned, movedRows),
		fmt.Sprintf("移管できないもの%d件は旧部署に残置", p.SelectedBlocked()),
		fmt.Sprintf("終了した案件%d件と過去の担当先%d件は履歴のまま", p.TerminalOwned, p.PastRecipientRows),
		childNote)
	if opts.TransferUsers && p.WatcherCount > 0 {
		if opts.WatcherAction == "remove" {
			parts = append(parts, fmt.Sprintf("関係者%d件を解除", removedWatchers))
		} else {
			parts = append(parts, fmt.Sprintf("関係者%d件を維持", p.WatcherCount))
		}
	}
	if clearedPeople > 0 {
		parts = append(parts, fmt.Sprintf("後継部署で有効でない担当者%d件を未指定に", clearedPeople))
	}
	if err := s.auditTx(tx, actorID, "admin.org_restructure", "organization", unitID,
		strings.Join(parts, "／")); err != nil {
		return p, err
	}
	return p, tx.Commit()
}
