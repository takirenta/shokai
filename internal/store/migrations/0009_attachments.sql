-- Attachments (requirement C-05; architecture doc §2.3).
--
-- The DB holds metadata only. File bytes live on disk under the
-- data directory at attachments/<case_id>/<storage_name>, where
-- storage_name is a UUID generated at upload time — the original
-- filename is never used as a path (same-name collisions and path
-- traversal). Backup is "copy shokai.db + the attachments/
-- directory" (architecture doc §2.3), which this layout satisfies.
--
-- The requirements' Attachment entity is case-level only (no
-- recipient-assignment link), so there is deliberately no
-- case_recipient_id column.
--
-- Deletion is logical (deleted_at), per the requirements' general
-- rule (§5.1: records are not physically deleted); the add/delete
-- history itself lives in the audit log (C-05). The file bytes are
-- kept on disk with the row, but a deleted attachment is never
-- listed or served.
CREATE TABLE attachments (
    id           INTEGER PRIMARY KEY,
    case_id      INTEGER NOT NULL REFERENCES cases (id) ON DELETE CASCADE,
    file_name    TEXT NOT NULL,
    content_type TEXT NOT NULL DEFAULT '',
    size         INTEGER NOT NULL DEFAULT 0,
    storage_name TEXT NOT NULL,
    uploaded_by  INTEGER REFERENCES users (id),
    created_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    deleted_at   TEXT
);

CREATE INDEX idx_attachments_case ON attachments (case_id);
