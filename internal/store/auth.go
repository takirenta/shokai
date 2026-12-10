package store

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"

	"shokai/internal/model"
)

// --- Authentication queries -----------------------------------------
//
// These are the only queries that select password_hash. The plain
// user queries in queries.go deliberately never load it, so the hash
// cannot leak into template data by accident.

// scanAuthUser scans a user row including the auth columns.
func scanAuthUser(row interface{ Scan(...any) error }) (model.User, error) {
	var u model.User
	var created, hash, lastLogin string
	var mustChange, disabled int
	err := row.Scan(&u.ID, &u.OrgID, &u.Name, &u.Email, &u.Role, &created,
		&hash, &mustChange, &disabled, &lastLogin)
	u.CreatedAt = ParseTime(created)
	u.LastLoginAt = ParseTime(lastLogin)
	u.PasswordHash = hash
	u.MustChangePassword = mustChange != 0
	u.Disabled = disabled != 0
	return u, err
}

const authUserSelect = `
SELECT id, org_id, name, email, role, created_at,
       password_hash, must_change_password, disabled, COALESCE(last_login_at, '')
FROM users`

// GetUserByLoginID returns the user with the given login ID (the
// email column doubles as the login ID), including auth fields.
func (s *Store) GetUserByLoginID(loginID string) (model.User, error) {
	return scanAuthUser(s.db.QueryRow(authUserSelect+` WHERE email = ?`, loginID))
}

// GetUserAuth is GetUser with the auth fields populated.
func (s *Store) GetUserAuth(id int64) (model.User, error) {
	return scanAuthUser(s.db.QueryRow(authUserSelect+` WHERE id = ?`, id))
}

// CreateUser inserts a user with a password hash and returns its ID.
// Used by the create-admin CLI (and, later, the admin UI).
func (s *Store) CreateUser(orgID int64, name, loginID, role, passwordHash string, mustChange bool) (int64, error) {
	mc := 0
	if mustChange {
		mc = 1
	}
	res, err := s.db.Exec(`INSERT INTO users (org_id, name, email, role, password_hash, must_change_password)
		VALUES (?, ?, ?, ?, ?, ?)`, orgID, name, loginID, role, passwordHash, mc)
	if err != nil {
		return 0, fmt.Errorf("create user: %w", err)
	}
	return res.LastInsertId()
}

// CreateOrganization inserts an organization and returns its ID.
// Used by the create-admin CLI when the database is still empty.
func (s *Store) CreateOrganization(name, code string) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO organizations (name, code, kind, active, path, activated_at) VALUES (?, ?, 'internal', 1, ?, ?)`, name, code, name, Now())
	if err != nil {
		return 0, fmt.Errorf("create organization: %w", err)
	}
	return res.LastInsertId()
}

// SetPasswordHash replaces a user's password hash. When mustChange
// is true the user is forced to change it at next login (the flow
// for admin-issued initial/reset passwords, architecture §3.1/§5.2).
func (s *Store) SetPasswordHash(userID int64, hash string, mustChange bool) error {
	mc := 0
	if mustChange {
		mc = 1
	}
	_, err := s.db.Exec(`UPDATE users SET password_hash = ?, must_change_password = ? WHERE id = ?`,
		hash, mc, userID)
	return err
}

// RecordLogin stamps the last successful real login (migration
// 0017). Only the password login path calls it: a resumed session
// or the dev user switcher is not a login.
func (s *Store) RecordLogin(userID int64) error {
	_, err := s.db.Exec(`UPDATE users SET last_login_at = ? WHERE id = ?`, Now(), userID)
	return err
}

// CountUsers returns the number of user accounts (used to hint at
// first-run admin creation).
func (s *Store) CountUsers() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// --- Sessions ---------------------------------------------------------
//
// Server-side sessions (architecture doc §3.3). Lifetimes are enforced
// by the web layer: idle 8h from last_seen_at, absolute 24h from
// created_at. This layer only stores and retrieves.

func RandomToken() (string, error) {
	b := make([]byte, 32) // 256 bits
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// CreateSession creates a session for the user and returns it,
// including the CSRF token bound to the session.
func (s *Store) CreateSession(userID int64) (model.Session, error) {
	id, err := RandomToken()
	if err != nil {
		return model.Session{}, fmt.Errorf("session id: %w", err)
	}
	csrf, err := RandomToken()
	if err != nil {
		return model.Session{}, fmt.Errorf("csrf token: %w", err)
	}
	now := Now()
	if _, err := s.db.Exec(`INSERT INTO sessions (id, user_id, csrf_token, created_at, last_seen_at)
		VALUES (?, ?, ?, ?, ?)`, id, userID, csrf, now, now); err != nil {
		return model.Session{}, fmt.Errorf("insert session: %w", err)
	}
	return model.Session{
		ID: id, UserID: userID, CSRFToken: csrf,
		CreatedAt: ParseTime(now), LastSeenAt: ParseTime(now),
	}, nil
}

// GetSession returns the session with the given ID.
func (s *Store) GetSession(id string) (model.Session, error) {
	var sess model.Session
	var created, seen string
	err := s.db.QueryRow(`SELECT id, user_id, csrf_token, created_at, last_seen_at
		FROM sessions WHERE id = ?`, id).
		Scan(&sess.ID, &sess.UserID, &sess.CSRFToken, &created, &seen)
	sess.CreatedAt = ParseTime(created)
	sess.LastSeenAt = ParseTime(seen)
	return sess, err
}

// TouchSession updates last_seen_at (the idle-timeout clock).
func (s *Store) TouchSession(id string) error {
	_, err := s.db.Exec(`UPDATE sessions SET last_seen_at = ? WHERE id = ?`, Now(), id)
	return err
}

// DeleteSession removes one session (logout, expiry, reissue).
func (s *Store) DeleteSession(id string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE id = ?`, id)
	return err
}

// DeleteSessionsForUser removes all of a user's sessions except
// keepID ("" keeps none). Used on login (reissue) and on password
// change (reissue + invalidate the rest).
func (s *Store) DeleteSessionsForUser(userID int64, keepID string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE user_id = ? AND id <> ?`, userID, keepID)
	return err
}
