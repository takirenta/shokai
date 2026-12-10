-- File/link submission as the standard response method.
--
-- Existing cases with survey questions remain direct-form cases;
-- cases without questions become file/link cases. A submission is an
-- immutable recipient version. File bytes use the existing
-- attachments/<case_id>/<server-generated-name> directory, while
-- metadata here keeps them distinct from case-level templates and
-- originals. Links record a storage location only: their contents
-- are not copied or frozen by Shokai.

ALTER TABLE cases ADD COLUMN response_method TEXT NOT NULL DEFAULT 'file'
    CHECK (response_method IN ('file', 'form'));
UPDATE cases SET response_method = 'form'
WHERE EXISTS (SELECT 1 FROM questions q WHERE q.case_id = cases.id);

CREATE TABLE submissions (
    id                INTEGER PRIMARY KEY,
    case_recipient_id INTEGER NOT NULL REFERENCES case_recipients (id) ON DELETE CASCADE,
    version           INTEGER NOT NULL,
    submitted_by      INTEGER REFERENCES users (id),
    note              TEXT NOT NULL DEFAULT '',
    proxy             INTEGER NOT NULL DEFAULT 0,
    created_at        TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    UNIQUE (case_recipient_id, version)
);
CREATE TABLE submission_files (
    id            INTEGER PRIMARY KEY,
    submission_id INTEGER NOT NULL REFERENCES submissions (id) ON DELETE CASCADE,
    file_name     TEXT NOT NULL,
    content_type  TEXT NOT NULL DEFAULT '',
    size          INTEGER NOT NULL DEFAULT 0,
    storage_name  TEXT NOT NULL,
    sha256        TEXT NOT NULL
);
CREATE TABLE submission_links (
    id            INTEGER PRIMARY KEY,
    submission_id INTEGER NOT NULL REFERENCES submissions (id) ON DELETE CASCADE,
    location      TEXT NOT NULL,
    label         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_submissions_recipient ON submissions (case_recipient_id, version);
CREATE INDEX idx_submission_files_submission ON submission_files (submission_id);
CREATE INDEX idx_submission_links_submission ON submission_links (submission_id);
