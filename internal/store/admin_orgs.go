package store

import "shokai/internal/model"

// Store helpers for the admin organization-management UI
// (internal/web/admin_orgs.go, requirements U-04: 管理者は組織マスタ
// を管理できる).
//
// organizations.code holds the 全国地方公共団体コード and is UNIQUE.
// The organizations table has no disabled flag, so — unlike user
// accounts (U-06) — organizations are never disabled or deleted
// from the UI; they are only created and edited, and their history
// (cases sent/received, user accounts) stays attached.

// OrganizationSummary is one row of the admin organization list:
// the organization plus involvement counts that are cheap to
// compute with correlated subqueries.
type OrganizationSummary struct {
	model.Organization
	UserCount     int // user accounts belonging to the organization
	SentCount     int // cases this organization sent (sender_org_id)
	ReceivedCount int // cases addressed to it (case_recipients rows)
}

// ListOrganizationSummaries returns all organizations with their
// user / case involvement counts, ordered by ID.
func (s *Store) ListOrganizationSummaries() ([]OrganizationSummary, error) {
	rows, err := s.db.Query(`
		SELECT o.id, o.name, o.code, o.created_at,
			(SELECT COUNT(*) FROM users u WHERE u.org_id = o.id),
			(SELECT COUNT(*) FROM cases c WHERE c.sender_org_id = o.id),
			(SELECT COUNT(*) FROM case_recipients cr WHERE cr.org_id = o.id)
		FROM organizations o ORDER BY o.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrganizationSummary
	for rows.Next() {
		var sum OrganizationSummary
		var created string
		if err := rows.Scan(&sum.ID, &sum.Name, &sum.Code, &created,
			&sum.UserCount, &sum.SentCount, &sum.ReceivedCount); err != nil {
			return nil, err
		}
		sum.CreatedAt = ParseTime(created)
		out = append(out, sum)
	}
	return out, rows.Err()
}

// GetOrganization returns one organization by ID.
func (s *Store) GetOrganization(id int64) (model.Organization, error) {
	var o model.Organization
	var created string
	err := s.db.QueryRow(`SELECT id, name, code, created_at FROM organizations WHERE id = ?`, id).
		Scan(&o.ID, &o.Name, &o.Code, &created)
	o.CreatedAt = ParseTime(created)
	return o, err
}

// GetOrganizationByCode returns the organization with the given
// code (団体コード). Used for the uniqueness check on create/edit.
func (s *Store) GetOrganizationByCode(code string) (model.Organization, error) {
	var o model.Organization
	var created string
	err := s.db.QueryRow(`SELECT id, name, code, created_at FROM organizations WHERE code = ?`, code).
		Scan(&o.ID, &o.Name, &o.Code, &created)
	o.CreatedAt = ParseTime(created)
	return o, err
}

// UpdateOrganization changes an organization's name and code.
func (s *Store) UpdateOrganization(id int64, name, code string) error {
	_, err := s.db.Exec(`UPDATE organizations SET name = ?, code = ? WHERE id = ?`, name, code, id)
	return err
}
