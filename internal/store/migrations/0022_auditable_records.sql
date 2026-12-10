-- Records an auditor can use.
--
-- Direct form input becomes immutable versions, like file
-- submissions. answers.value stays as the latest-value cache the
-- aggregation and old exports read (written in the same transaction
-- as a version, never on its own by the web flow), and
-- answers.draft_value stays the answering unit's private draft.
-- Existing submitted values become ONE honest legacy baseline:
-- legacy=1, no actor, no time, no reason. The migration does not
-- know who submitted them, when, or how many corrections they went
-- through, and it does not invent any of that. Recipients with only
-- drafts or empty values get no baseline.
CREATE TABLE form_submissions (
    id                INTEGER PRIMARY KEY,
    case_recipient_id INTEGER NOT NULL REFERENCES case_recipients (id) ON DELETE CASCADE,
    version           INTEGER NOT NULL,
    submitted_by      INTEGER REFERENCES users (id),
    proxy             INTEGER NOT NULL DEFAULT 0,
    received_at       TEXT NOT NULL DEFAULT '',
    received_method   TEXT NOT NULL DEFAULT ''
                      CHECK (received_method IN ('', 'mail', 'shared_storage', 'paper', 'other')),
    correction_reason TEXT NOT NULL DEFAULT '',
    legacy            INTEGER NOT NULL DEFAULT 0,
    created_at        TEXT,
    UNIQUE (case_recipient_id, version)
);
CREATE TABLE form_submission_values (
    form_submission_id INTEGER NOT NULL REFERENCES form_submissions (id) ON DELETE CASCADE,
    question_id        INTEGER NOT NULL REFERENCES questions (id),
    value              TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (form_submission_id, question_id)
);
CREATE INDEX idx_form_submissions_recipient ON form_submissions (case_recipient_id, version);

INSERT INTO form_submissions (case_recipient_id, version, submitted_by, legacy, created_at)
SELECT r.id, 1, NULL, 1, NULL FROM case_recipients r
WHERE EXISTS (SELECT 1 FROM answers a WHERE a.case_recipient_id = r.id AND a.value <> '');
INSERT INTO form_submission_values (form_submission_id, question_id, value)
SELECT f.id, a.question_id, a.value FROM form_submissions f
JOIN answers a ON a.case_recipient_id = f.case_recipient_id
WHERE f.legacy = 1 AND a.value <> '';

-- One case-level choice: are storage links an acceptable submission?
-- Existing cases keep what they had (links allowed); the creation
-- screen asks explicitly. A link is always labelled 内容未固定
-- wherever it appears: only the location was recorded.
ALTER TABLE cases ADD COLUMN links_allowed INTEGER NOT NULL DEFAULT 1;

-- Deadline times ride beside the dates, never inside them: cadence
-- anchors, period filters and every date comparison keep reading
-- plain YYYY-MM-DD. '' = no time was stated (not 23:59, not 17:00).
ALTER TABLE cases ADD COLUMN deadline_time TEXT NOT NULL DEFAULT '';
ALTER TABLE cases ADD COLUMN internal_deadline_time TEXT NOT NULL DEFAULT '';
ALTER TABLE deadline_changes ADD COLUMN old_deadline_time TEXT NOT NULL DEFAULT '';
ALTER TABLE deadline_changes ADD COLUMN new_deadline_time TEXT NOT NULL DEFAULT '';

-- A per-recipient exception deadline: this one row was given a
-- different date/time, with a reason. The case deadline does not
-- move, and clearing the exception is itself audit-logged.
ALTER TABLE case_recipients ADD COLUMN deadline_override TEXT NOT NULL DEFAULT '';
ALTER TABLE case_recipients ADD COLUMN deadline_override_time TEXT NOT NULL DEFAULT '';
ALTER TABLE case_recipients ADD COLUMN deadline_override_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE case_recipients ADD COLUMN deadline_override_set_by INTEGER REFERENCES users (id);
ALTER TABLE case_recipients ADD COLUMN deadline_override_set_at TEXT;

-- The final submission of an external incoming case: what the
-- consolidating unit actually sent out, when, by what method, under
-- what document number. Shokai sends none of it; this is the record
-- made afterwards. Versioned and immutable, because a corrected
-- re-send to the outside is exactly what an auditor asks about.
-- Files carry the 0018 accident-hiding tombstone columns: a
-- consolidated file can contain the same sensitive mistake a
-- recipient file can.
CREATE TABLE final_submissions (
    id           INTEGER PRIMARY KEY,
    case_id      INTEGER NOT NULL REFERENCES cases (id) ON DELETE CASCADE,
    version      INTEGER NOT NULL,
    submitted_at TEXT NOT NULL,
    method       TEXT NOT NULL
                 CHECK (method IN ('mail', 'external_system', 'shared_storage', 'paper', 'other')),
    doc_number   TEXT NOT NULL DEFAULT '',
    note         TEXT NOT NULL DEFAULT '',
    recorded_by  INTEGER REFERENCES users (id),
    created_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    UNIQUE (case_id, version)
);
CREATE TABLE final_submission_files (
    id                  INTEGER PRIMARY KEY,
    final_submission_id INTEGER NOT NULL REFERENCES final_submissions (id) ON DELETE CASCADE,
    file_name           TEXT NOT NULL,
    content_type        TEXT NOT NULL DEFAULT '',
    size                INTEGER NOT NULL DEFAULT 0,
    storage_name        TEXT NOT NULL,
    sha256              TEXT NOT NULL,
    hidden_at           TEXT,
    hidden_by           INTEGER REFERENCES users (id),
    hidden_reason_category TEXT NOT NULL DEFAULT ''
        CHECK (hidden_reason_category IN ('', 'personal_data', 'confidential', 'wrong_destination', 'other_sensitive')),
    purged_at           TEXT
);
CREATE TABLE final_submission_links (
    id                  INTEGER PRIMARY KEY,
    final_submission_id INTEGER NOT NULL REFERENCES final_submissions (id) ON DELETE CASCADE,
    location            TEXT NOT NULL,
    label               TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_final_submissions_case ON final_submissions (case_id, version);

-- Source IP of new audit events. RemoteAddr only: X-Forwarded-For
-- is never trusted (see docs/install.md — behind a proxy this is
-- the proxy's address, and that limitation is stated rather than
-- papered over with a spoofable header). '' for CLI / system events
-- and for every row that predates this migration.
ALTER TABLE audit_log ADD COLUMN source_ip TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_audit_actor ON audit_log (actor_user_id, id);
CREATE INDEX idx_audit_entity ON audit_log (entity_type, entity_id, id);
CREATE INDEX idx_audit_action ON audit_log (action, id);
