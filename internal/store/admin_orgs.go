package store

import (
	"errors"
	"fmt"
	"sort"

	"shokai/internal/model"
)

// Internal units and external counterparty records share the
// organizations table because cases already reference both as sender
// or recipient. Kind is the hard boundary: only internal units are
// hierarchical and hold accounts; external rows are an address book.

var ErrInvalidOrganization = errors.New("invalid organization")

const organizationSelect = `SELECT o.id, o.name, o.code, o.kind, COALESCE(o.parent_id,0), o.sort_order, o.active, o.path, o.created_at, o.contact_name, o.contact_department, o.contact_email, o.contact_phone,
 COALESCE(o.successor_org_id,0), COALESCE(NULLIF(su.path,''), su.name, ''), COALESCE(o.activated_at,''), COALESCE(o.deactivated_at,'')
 FROM organizations o LEFT JOIN organizations su ON su.id = o.successor_org_id`

func scanOrganization(row interface{ Scan(...any) error }) (model.Organization, error) {
	var o model.Organization
	var active int
	var created, activated, deactivated string
	err := row.Scan(&o.ID, &o.Name, &o.Code, &o.Kind, &o.ParentID, &o.SortOrder, &active, &o.Path, &created, &o.ContactName, &o.ContactDepartment, &o.ContactEmail, &o.ContactPhone,
		&o.SuccessorOrgID, &o.SuccessorName, &activated, &deactivated)
	o.Active = active != 0
	o.CreatedAt = ParseTime(created)
	o.ActivatedAt = ParseTime(activated)
	o.DeactivatedAt = ParseTime(deactivated)
	if o.Path == "" {
		o.Path = o.Name
	}
	return o, err
}

func (s *Store) listOrganizationsRaw() ([]model.Organization, error) {
	return listOrganizationsRaw(s.db)
}

func listOrganizationsRaw(q querier) ([]model.Organization, error) {
	rows, err := q.Query(organizationSelect + ` ORDER BY o.sort_order, o.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Organization
	for rows.Next() {
		o, err := scanOrganization(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ListOrganizations returns internal units in tree order, then the
// external master. Parent access is never inferred from this tree.
func (s *Store) ListOrganizations() ([]model.Organization, error) {
	all, err := s.listOrganizationsRaw()
	if err != nil {
		return nil, err
	}
	children := map[int64][]model.Organization{}
	var external []model.Organization
	ids := map[int64]bool{}
	for _, o := range all {
		ids[o.ID] = true
	}
	for _, o := range all {
		if o.Kind == model.OrgKindExternal {
			external = append(external, o)
			continue
		}
		parent := o.ParentID
		if !ids[parent] {
			parent = 0
		}
		children[parent] = append(children[parent], o)
	}
	var out []model.Organization
	seen := map[int64]bool{}
	var walk func(int64)
	walk = func(parent int64) {
		for _, o := range children[parent] {
			if seen[o.ID] {
				continue
			}
			seen[o.ID] = true
			out = append(out, o)
			walk(o.ID)
		}
	}
	walk(0)
	for _, o := range all { // defensive: corrupt cycle rows remain visible to admin
		if o.Kind == model.OrgKindInternal && !seen[o.ID] {
			out = append(out, o)
		}
	}
	sort.SliceStable(external, func(i, j int) bool {
		if external[i].SortOrder != external[j].SortOrder {
			return external[i].SortOrder < external[j].SortOrder
		}
		return external[i].Name < external[j].Name
	})
	return append(out, external...), nil
}

func (s *Store) GetOrganization(id int64) (model.Organization, error) {
	return scanOrganization(s.db.QueryRow(organizationSelect+` WHERE o.id=?`, id))
}
func (s *Store) GetOrganizationByCode(code string) (model.Organization, error) {
	return scanOrganization(s.db.QueryRow(organizationSelect+` WHERE o.code=?`, code))
}

func getOrganizationQ(q querier, id int64) (model.Organization, error) {
	return scanOrganization(q.QueryRow(organizationSelect+` WHERE o.id=?`, id))
}

func (s *Store) validateOrganization(o model.Organization) error {
	return validateOrganizationQ(s.db, o)
}

func validateOrganizationQ(q querier, o model.Organization) error {
	if o.Name == "" || o.Code == "" || (o.Kind != model.OrgKindInternal && o.Kind != model.OrgKindExternal) {
		return ErrInvalidOrganization
	}
	if o.Kind == model.OrgKindExternal {
		if o.ParentID != 0 {
			return ErrInvalidOrganization
		}
		if o.ID > 0 {
			var n int
			if err := q.QueryRow(`SELECT (SELECT COUNT(*) FROM users WHERE org_id=?) + (SELECT COUNT(*) FROM organizations WHERE parent_id=?)`, o.ID, o.ID).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return ErrInvalidOrganization
			}
		}
		return nil
	}
	if o.ParentID == 0 {
		return nil
	}
	if o.ParentID == o.ID {
		return ErrInvalidOrganization
	}
	// Walk ancestors: parent must be internal and must not lead back here.
	for id, depth := o.ParentID, 0; id != 0; depth++ {
		if depth > 100 || id == o.ID {
			return ErrInvalidOrganization
		}
		parent, err := getOrganizationQ(q, id)
		if err != nil || parent.Kind != model.OrgKindInternal {
			return ErrInvalidOrganization
		}
		id = parent.ParentID
	}
	return nil
}

func (s *Store) refreshOrganizationPaths() error { return refreshOrganizationPathsQ(s.db) }

func refreshOrganizationPathsQ(q querier) error {
	all, err := listOrganizationsRaw(q)
	if err != nil {
		return err
	}
	byID := map[int64]model.Organization{}
	for _, o := range all {
		byID[o.ID] = o
	}
	var path func(model.Organization, map[int64]bool) string
	path = func(o model.Organization, seen map[int64]bool) string {
		if o.Kind != model.OrgKindInternal || o.ParentID == 0 || seen[o.ID] {
			return o.Name
		}
		seen[o.ID] = true
		parent, ok := byID[o.ParentID]
		if !ok {
			return o.Name
		}
		return path(parent, seen) + "／" + o.Name
	}
	for _, o := range all {
		if _, err := q.Exec(`UPDATE organizations SET path=? WHERE id=?`, path(o, map[int64]bool{}), o.ID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) CreateOrganizationFull(o model.Organization) (int64, error) {
	if o.Kind == "" {
		o.Kind = model.OrgKindInternal
	}
	if err := s.validateOrganization(o); err != nil {
		return 0, err
	}
	var parent any
	if o.ParentID > 0 {
		parent = o.ParentID
	}
	active := 0
	if o.Active {
		active = 1
	}
	var activated any
	if o.Active {
		activated = Now()
	}
	res, err := s.db.Exec(`INSERT INTO organizations(name,code,kind,parent_id,sort_order,active,path,contact_name,contact_department,contact_email,contact_phone,activated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		o.Name, o.Code, o.Kind, parent, o.SortOrder, active, o.Name, o.ContactName, o.ContactDepartment, o.ContactEmail, o.ContactPhone, activated)
	if err != nil {
		return 0, fmt.Errorf("create organization: %w", err)
	}
	id, _ := res.LastInsertId()
	return id, s.refreshOrganizationPaths()
}

func (s *Store) UpdateOrganizationFull(o model.Organization) error {
	return s.UpdateOrganizationFullBy(0, o)
}

// UpdateOrganizationFullBy is UpdateOrganizationFull with the actor
// recorded on a former-name row. A rename and its history row land
// in one transaction, paths included, so an old name is never lost
// to a half-applied edit. The successor pointer is not the edit
// form's to set: it survives ordinary edits, and is cleared only
// when the unit becomes active again or stops being internal
// (restructuring.go owns naming one).
func (s *Store) UpdateOrganizationFullBy(actorID int64, o model.Organization) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := validateOrganizationQ(tx, o); err != nil {
		return err
	}
	old, err := getOrganizationQ(tx, o.ID)
	if err != nil {
		return err
	}
	if err := recordOrganizationRename(tx, actorID, old, o.Name); err != nil {
		return err
	}
	var parent any
	if o.ParentID > 0 {
		parent = o.ParentID
	}
	active := 0
	if o.Active {
		active = 1
	}
	// Activation/deactivation times move only on a real transition;
	// re-saving a form must not make a unit "new" again.
	activated, deactivated := timeOrNil(old.ActivatedAt), timeOrNil(old.DeactivatedAt)
	successor := any(nil)
	if old.SuccessorOrgID > 0 {
		successor = old.SuccessorOrgID
	}
	if o.Active && !old.Active {
		activated, deactivated = Now(), nil
	}
	if !o.Active && old.Active {
		deactivated = Now()
	}
	if o.Active || o.Kind != model.OrgKindInternal {
		successor = nil
	}
	if _, err := tx.Exec(`UPDATE organizations SET name=?,code=?,kind=?,parent_id=?,sort_order=?,active=?,contact_name=?,contact_department=?,contact_email=?,contact_phone=?,successor_org_id=?,activated_at=?,deactivated_at=? WHERE id=?`,
		o.Name, o.Code, o.Kind, parent, o.SortOrder, active, o.ContactName, o.ContactDepartment, o.ContactEmail, o.ContactPhone, successor, activated, deactivated, o.ID); err != nil {
		return err
	}
	if err := refreshOrganizationPathsQ(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) UpdateOrganization(id int64, name, code string) error {
	o, err := s.GetOrganization(id)
	if err != nil {
		return err
	}
	o.Name, o.Code = name, code
	return s.UpdateOrganizationFull(o)
}

type OrganizationSummary struct {
	model.Organization
	UserCount     int
	SentCount     int
	ReceivedCount int
	FormerNames   []model.OrganizationNameHistory
}

func (s *Store) ListOrganizationSummaries() ([]OrganizationSummary, error) {
	orgs, err := s.ListOrganizations()
	if err != nil {
		return nil, err
	}
	histories, err := s.OrganizationNameHistories()
	if err != nil {
		return nil, err
	}
	out := make([]OrganizationSummary, 0, len(orgs))
	for _, o := range orgs {
		sum := OrganizationSummary{Organization: o, FormerNames: histories[o.ID]}
		err := s.db.QueryRow(`SELECT
			(SELECT COUNT(*) FROM users WHERE org_id=?),
			(SELECT COUNT(*) FROM cases WHERE sender_org_id=?),
			(SELECT COUNT(*) FROM case_recipients WHERE org_id=?)`, o.ID, o.ID, o.ID).
			Scan(&sum.UserCount, &sum.SentCount, &sum.ReceivedCount)
		if err != nil {
			return nil, err
		}
		out = append(out, sum)
	}
	return out, nil
}
