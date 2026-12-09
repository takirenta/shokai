-- Shokai initial schema.
--
-- Conventions:
--   * Timestamps are stored as TEXT in RFC3339 / ISO-8601 UTC
--     (SQLite has no native datetime type).
--   * Dates (deadline) are stored as TEXT "YYYY-MM-DD".
--   * Organizations and users are separate tables from day one so the
--     data model survives the move to multi-organization, self-hosted
--     and (phase 2) federated deployments.

CREATE TABLE organizations (
    id         INTEGER PRIMARY KEY,
    name       TEXT NOT NULL,
    code       TEXT NOT NULL UNIQUE,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

CREATE TABLE users (
    id         INTEGER PRIMARY KEY,
    org_id     INTEGER NOT NULL REFERENCES organizations (id),
    name       TEXT NOT NULL,
    email      TEXT NOT NULL UNIQUE,
    role       TEXT NOT NULL DEFAULT 'member',
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

CREATE TABLE cases (
    id            INTEGER PRIMARY KEY,
    direction     TEXT NOT NULL CHECK (direction IN ('outgoing', 'incoming')),
    title         TEXT NOT NULL,
    description   TEXT NOT NULL DEFAULT '',
    sender_org_id INTEGER NOT NULL REFERENCES organizations (id),
    owner_user_id INTEGER REFERENCES users (id),
    deadline      TEXT,
    status        TEXT NOT NULL DEFAULT 'draft',
    created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    updated_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

-- One row per (case, destination organization). Tracks that
-- organization's answer status independently of the others.
CREATE TABLE case_recipients (
    id               INTEGER PRIMARY KEY,
    case_id          INTEGER NOT NULL REFERENCES cases (id) ON DELETE CASCADE,
    org_id           INTEGER NOT NULL REFERENCES organizations (id),
    assigned_user_id INTEGER REFERENCES users (id),
    status           TEXT NOT NULL DEFAULT 'not_sent'
                     CHECK (status IN ('not_sent', 'sent', 'answered', 'reviewing', 'returned', 'done')),
    responded_at     TEXT,
    created_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    updated_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    UNIQUE (case_id, org_id)
);

-- Survey items （調査項目） belonging to a case.
CREATE TABLE questions (
    id       INTEGER PRIMARY KEY,
    case_id  INTEGER NOT NULL REFERENCES cases (id) ON DELETE CASCADE,
    position INTEGER NOT NULL,
    label    TEXT NOT NULL,
    type     TEXT NOT NULL CHECK (type IN ('text', 'number', 'select', 'free')),
    options  TEXT NOT NULL DEFAULT '', -- newline-separated, for type = 'select'
    required INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE answers (
    id                INTEGER PRIMARY KEY,
    case_recipient_id INTEGER NOT NULL REFERENCES case_recipients (id) ON DELETE CASCADE,
    question_id       INTEGER NOT NULL REFERENCES questions (id) ON DELETE CASCADE,
    value             TEXT NOT NULL DEFAULT '',
    updated_at        TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    UNIQUE (case_recipient_id, question_id)
);

-- Audit trail （監査証跡）: who did what, when.
CREATE TABLE audit_log (
    id            INTEGER PRIMARY KEY,
    actor_user_id INTEGER REFERENCES users (id),
    action        TEXT NOT NULL,
    entity_type   TEXT NOT NULL,
    entity_id     INTEGER,
    detail        TEXT NOT NULL DEFAULT '',
    created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

CREATE INDEX idx_cases_direction ON cases (direction);
CREATE INDEX idx_recipients_case ON case_recipients (case_id);
CREATE INDEX idx_questions_case ON questions (case_id);
CREATE INDEX idx_answers_recipient ON answers (case_recipient_id);
CREATE INDEX idx_audit_created ON audit_log (created_at);
