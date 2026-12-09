package store

import "shokai/internal/model"

// Store helpers for the admin user-management UI
// (internal/web/admin_users.go). Kept in their own file because
// ListUsersForAdmin is the one list query that loads the auth
// columns (disabled / must_change_password); the plain queries in
// queries.go deliberately never touch them.

// ListUsersForAdmin returns all users including the auth-state
// columns, ordered by organization then ID. The password hash comes
// along via scanAuthUser but callers must never render it.
func (s *Store) ListUsersForAdmin() ([]model.User, error) {
	rows, err := s.db.Query(authUserSelect + ` ORDER BY org_id, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.User
	for rows.Next() {
		u, err := scanAuthUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// SetUserDisabled toggles the disabled flag. Accounts are disabled,
// never deleted (requirements U-06), so audit-log actor references
// and case ownership history stay intact.
func (s *Store) SetUserDisabled(userID int64, disabled bool) error {
	d := 0
	if disabled {
		d = 1
	}
	_, err := s.db.Exec(`UPDATE users SET disabled = ? WHERE id = ?`, d, userID)
	return err
}

// CountActiveAdmins counts the non-disabled administrators of an
// organization, optionally excluding one user. The admin UI uses it
// to enforce the "last active admin cannot be disabled" guard rail.
func (s *Store) CountActiveAdmins(orgID, excludeUserID int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users
		WHERE org_id = ? AND role = 'admin' AND disabled = 0 AND id <> ?`,
		orgID, excludeUserID).Scan(&n)
	return n, err
}

// UpdateUserProfile changes a user's name, login ID (email), role
// and organization (admin user edit screen). The password is never
// touched here: reissue is the separate reset flow (§5.2). Callers
// are responsible for the guard rails (last active admin, own role)
// and for invalidating the user's sessions when the role or
// organization — both authorization inputs — changes.
func (s *Store) UpdateUserProfile(userID, orgID int64, name, email, role string) error {
	_, err := s.db.Exec(`UPDATE users SET org_id = ?, name = ?, email = ?, role = ? WHERE id = ?`,
		orgID, name, email, role, userID)
	return err
}

// GenerateInitialPassword returns a random initial password for an
// admin-issued account (architecture doc §5.2: issued by the admin,
// shown once, must be changed at first/next login). It mirrors the
// generator used by the create-admin / reset-password CLI commands
// in cmd/shokai.
func GenerateInitialPassword() (string, error) {
	tok, err := RandomToken()
	if err != nil {
		return "", err
	}
	return tok[:20], nil
}
