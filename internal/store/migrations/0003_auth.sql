-- Real authentication (architecture doc §3, §5.2):
--   * users gain a password hash (Argon2id, PHC-encoded; empty means
--     "no password set yet"), a must-change flag for admin-issued
--     initial passwords, and a disabled flag (accounts are disabled,
--     not deleted, so audit history keeps its actor references).
--   * sessions are server-side rows; the browser holds only the
--     opaque 256-bit session ID. Each session carries the CSRF token
--     bound to it (architecture doc §5.3).

ALTER TABLE users ADD COLUMN password_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN must_change_password INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0;

CREATE TABLE sessions (
    id           TEXT PRIMARY KEY,
    user_id      INTEGER NOT NULL REFERENCES users (id),
    csrf_token   TEXT NOT NULL,
    created_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    last_seen_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

CREATE INDEX idx_sessions_user ON sessions (user_id);
