package store

import (
	"errors"

	"shokai/internal/model"
)

var ErrInvalidCaseParties = errors.New("invalid case parties")

// ErrLegacyExternalOutgoing refuses creating a new external-outgoing
// case by any path (direct, audited, bulk, duplication, next
// edition). Phase 1 is internal consolidation only, differing by
// origin; cases stored as external_outgoing before this correction
// stay viewable, exportable, finishable and archivable, but spawn
// nothing. The text is user-facing Japanese on purpose.
var ErrLegacyExternalOutgoing = errors.New("旧・外部への発照会（記録）は新規に作成できません。案件は組織内の取りまとめのみで、起点が組織内か外部かだけが違います。既存の旧案件は閲覧・完了・アーカイブできます")

// ValidateCaseParties enforces the party shape of each stored kind,
// including the legacy external-outgoing shape. That is deliberate:
// this runs on edits of existing cases too, and a legacy case must
// stay editable and finishable, not trapped. Refusing NEW legacy
// cases is a separate, creation-only check (normalizeNewCase, plus
// explicit source checks in duplication and next edition), never
// this function. existing
// contains organization IDs already on an edited case, so a unit made
// inactive by a reorganization stays visible/editable there while new
// assignments can only choose active rows.
func (s *Store) ValidateCaseParties(kind string, senderID, ownerID int64, recipientIDs []int64, existing map[int64]bool) error {
	if len(recipientIDs) == 0 {
		return ErrInvalidCaseParties
	}
	get := func(id int64) (model.Organization, bool) {
		o, err := s.GetOrganization(id)
		return o, err == nil && (o.Active || existing[id])
	}
	sender, ok1 := get(senderID)
	owner, ok2 := get(ownerID)
	if !ok1 || !ok2 || owner.Kind != model.OrgKindInternal {
		return ErrInvalidCaseParties
	}
	var recipientKind string
	switch kind {
	case model.CaseKindInternal:
		if sender.Kind != model.OrgKindInternal || senderID != ownerID {
			return ErrInvalidCaseParties
		}
		recipientKind = model.OrgKindInternal
	case model.CaseKindExternalIncoming:
		if sender.Kind != model.OrgKindExternal {
			return ErrInvalidCaseParties
		}
		recipientKind = model.OrgKindInternal
	case model.CaseKindExternalOutgoing:
		if sender.Kind != model.OrgKindInternal || senderID != ownerID {
			return ErrInvalidCaseParties
		}
		recipientKind = model.OrgKindExternal
	default:
		return ErrInvalidCaseParties
	}
	seen := map[int64]bool{}
	for _, id := range recipientIDs {
		o, ok := get(id)
		if !ok || seen[id] || o.Kind != recipientKind || (kind != model.CaseKindExternalIncoming && id == senderID) {
			return ErrInvalidCaseParties
		}
		seen[id] = true
	}
	return nil
}

// IssueCase changes a draft to sent and every not-sent recipient to
// sent in one transaction. Staff no longer flip recipients one by one.
func (s *Store) IssueCase(caseID int64) error { return s.IssueCaseFrom(caseID, "") }
func (s *Store) IssueCaseFrom(caseID int64, from string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := ensureCaseWritable(tx, caseID); err != nil {
		return err
	}
	q := `UPDATE cases SET status='sent',updated_at=? WHERE id=?`
	args := []any{Now(), caseID}
	if from != "" {
		q += ` AND status=?`
		args = append(args, from)
	}
	res, err := tx.Exec(q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); from != "" && n != 1 {
		return ErrStatusChanged
	}
	if _, err := tx.Exec(`UPDATE case_recipients SET status='sent',updated_at=? WHERE case_id=? AND status='not_sent'`, Now(), caseID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) AssignRecipientUser(recipientID, userID int64) error {
	if err := s.ensureRecipientWritable(recipientID); err != nil {
		return err
	}
	var v any
	if userID > 0 {
		v = userID
	}
	_, err := s.db.Exec(`UPDATE case_recipients SET assigned_user_id=?,updated_at=? WHERE id=?`, v, Now(), recipientID)
	return err
}

type InternalUnitImport struct {
	Code, Name, ParentCode string
	SortOrder              int
	Active                 bool
}

// ImportInternalUnits upserts internal units by code in two passes,
// so parent rows may appear after children. It deliberately does not
// import people or external organizations.
func (s *Store) ImportInternalUnits(rows []InternalUnitImport) (int, error) {
	return s.ImportInternalUnitsBy(0, rows)
}

// ImportInternalUnitsBy records the actor on former-name rows. A
// row that would deactivate an existing active unit is refused
// before anything is written: deactivation is the restructuring
// preview's decision (successor, open work, watchers), never a
// side effect of a spreadsheet column. Creating a row already
// inactive, and reactivating, stay ordinary import work.
func (s *Store) ImportInternalUnitsBy(actorID int64, rows []InternalUnitImport) (int, error) {
	seen := map[string]bool{}
	for _, r := range rows {
		if r.Code == "" || r.Name == "" || seen[r.Code] {
			return 0, ErrInvalidOrganization
		}
		seen[r.Code] = true
		if o, err := s.GetOrganizationByCode(r.Code); err == nil &&
			(o.Kind != model.OrgKindInternal || (o.Active && !r.Active)) {
			return 0, ErrInvalidOrganization
		}
	}
	for _, r := range rows {
		if o, err := s.GetOrganizationByCode(r.Code); err == nil {
			o.Name = r.Name
			o.SortOrder = r.SortOrder
			o.Active = r.Active
			if err := s.UpdateOrganizationFullBy(actorID, o); err != nil {
				return 0, err
			}
		} else if _, err := s.CreateOrganizationFull(model.Organization{Name: r.Name, Code: r.Code, Kind: model.OrgKindInternal, SortOrder: r.SortOrder, Active: r.Active}); err != nil {
			return 0, err
		}
	}
	for _, r := range rows {
		o, _ := s.GetOrganizationByCode(r.Code)
		o.ParentID = 0
		if r.ParentCode != "" {
			p, err := s.GetOrganizationByCode(r.ParentCode)
			if err != nil || p.Kind != model.OrgKindInternal {
				return 0, ErrInvalidOrganization
			}
			o.ParentID = p.ID
		}
		if err := s.UpdateOrganizationFullBy(actorID, o); err != nil {
			return 0, err
		}
	}
	return len(rows), nil
}
