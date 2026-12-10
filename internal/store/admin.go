package store

import (
	"strings"

	"shokai/internal/model"
)

// Store helpers for the admin user-management UI
// (internal/web/admin_users.go). Kept in their own file because
// ListUsersForAdmin is the one list query that loads the auth
// columns (disabled / must_change_password); the plain queries in
// queries.go deliberately never touch them.

// ListUsersForAdmin returns all users including the auth-state
// columns, ordered by organization then ID. The password hash comes
// along via scanAuthUser but callers must never render it.
func (s *Store) ListUsersForAdmin() ([]model.User, error) {
	return listAuthUsers(s.db)
}

// SearchUsersForAdmin is the admin list narrowed by a free-text
// query (name, login ID / email, or the numeric user ID) and,
// optionally, one unit. The query is a plain substring: LIKE
// wildcards typed into the box are escaped, not honoured.
func (s *Store) SearchUsersForAdmin(query string, orgID int64) ([]model.User, error) {
	q := authUserSelect + ` WHERE 1=1`
	var args []any
	if query = strings.TrimSpace(query); query != "" {
		esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(query)
		like := "%" + esc + "%"
		q += ` AND (name LIKE ? ESCAPE '\' OR email LIKE ? ESCAPE '\' OR CAST(id AS TEXT) = ?)`
		args = append(args, like, like, query)
	}
	if orgID > 0 {
		q += ` AND org_id = ?`
		args = append(args, orgID)
	}
	rows, err := s.db.Query(q+` ORDER BY org_id, id`, args...)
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

// CountActiveAdmins counts the non-disabled administrators of the
// whole organization — every internal unit together — optionally
// excluding one user. One installation is one organization, and
// account management is not unit-scoped, so the last-administrator
// guard must not be either: a unit with no administrator of its own
// is normal, and moving the last administrator to another unit
// changes nothing about who can administer. Only disabling or
// demoting them does.
func (s *Store) CountActiveAdmins(excludeUserID int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users u
		JOIN organizations o ON o.id = u.org_id AND o.kind = 'internal'
		WHERE u.role = 'admin' AND u.disabled = 0 AND u.id <> ?`,
		excludeUserID).Scan(&n)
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
