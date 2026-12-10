-- Exceptions without lying, and complete submission sets.
--
-- Five years of real use produce rows that are neither submitted nor
-- missing: a unit with nothing to report （該当なし）, a unit that
-- should never have been asked （対象外）, a case called off
-- （中止・無効， a plain status value — cases.status has no CHECK),
-- material that arrived by mail and was entered by the
-- consolidating unit, and closures with rows still open. Forcing
-- those into 完了 or leaving them 未提出 is what brings the
-- hand-painted spreadsheet back, so each gets its own record:
--
--   * case_recipients.status gains 'not_applicable' and 'excluded'.
--     SQLite cannot widen a CHECK in place, so the table is rebuilt.
--     Unlike 0005/0011 this rebuilds only case_recipients: the
--     migrator now follows SQLite's documented procedure (foreign
--     keys off for the migration transaction, foreign_key_check
--     before commit), so the tables referencing case_recipients by
--     name — answers, comments, reminders, extension_requests,
--     submissions — keep their rows and their references untouched.
--   * status_reason / status_set_by / status_set_at on both cases
--     and case_recipients hold the reason recorded with the CURRENT
--     status. History is not duplicated here: the audit log already
--     carries every transition with its reason, and a 差し戻し reason
--     also lands in the recipient's Q&A thread.
--   * submissions gains received_at / received_method for proxy
--     registrations: when the material actually arrived and by what
--     channel, separate from created_at (when it was typed in).
--     Direct submissions and pre-0016 proxy rows keep '' — the old
--     rows honestly do not know, and nothing invents a date for them.
--   * submission_files / submission_links gain carried: the item
--     was brought forward unchanged from the previous version, so a
--     version is always the complete set. A carried file reuses the
--     original storage_name (bytes once on disk; versions are
--     immutable and submission files are never deleted). A carried
--     link is only a location — its contents were never frozen.

CREATE TABLE case_recipients_new (
    id               INTEGER PRIMARY KEY,
    case_id          INTEGER NOT NULL REFERENCES cases (id) ON DELETE CASCADE,
    org_id           INTEGER NOT NULL REFERENCES organizations (id),
    assigned_user_id INTEGER REFERENCES users (id),
    status           TEXT NOT NULL DEFAULT 'not_sent'
                     CHECK (status IN ('not_sent', 'sent', 'drafting', 'answered', 'reviewing', 'returned', 'done', 'not_applicable', 'excluded')),
    responded_at     TEXT,
    created_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    updated_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    status_reason    TEXT NOT NULL DEFAULT '',
    status_set_by    INTEGER REFERENCES users (id),
    status_set_at    TEXT,
    UNIQUE (case_id, org_id)
);

INSERT INTO case_recipients_new (id, case_id, org_id, assigned_user_id, status, responded_at, created_at, updated_at)
SELECT id, case_id, org_id, assigned_user_id, status, responded_at, created_at, updated_at
FROM case_recipients;

DROP TABLE case_recipients;
ALTER TABLE case_recipients_new RENAME TO case_recipients;
CREATE INDEX idx_recipients_case ON case_recipients (case_id);

ALTER TABLE cases ADD COLUMN status_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE cases ADD COLUMN status_set_by INTEGER REFERENCES users (id);
ALTER TABLE cases ADD COLUMN status_set_at TEXT;

ALTER TABLE submissions ADD COLUMN received_at TEXT NOT NULL DEFAULT '';
ALTER TABLE submissions ADD COLUMN received_method TEXT NOT NULL DEFAULT ''
    CHECK (received_method IN ('', 'mail', 'shared_storage', 'paper', 'other'));

ALTER TABLE submission_files ADD COLUMN carried INTEGER NOT NULL DEFAULT 0;
ALTER TABLE submission_links ADD COLUMN carried INTEGER NOT NULL DEFAULT 0;
