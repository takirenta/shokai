-- Accident exit: hiding a submitted file or a comment/Q&A post that
-- contains a sensitive mistake (personal data pasted into a thread,
-- the wrong unit's file submitted, ...).
--
-- Hiding is NOT deletion and NOT an edit path. The row stays, with
-- who hid it, when, and a reason CATEGORY; every read path in the
-- store masks the content (filename / hash / storage name / body)
-- from the moment hidden_at is set, so UI, downloads, ZIP, CSV and
-- JSON all show only the tombstone. There is deliberately no
-- free-text reason column: a detail field is where the sensitive
-- fact itself would be typed back in ("○○さんの住所が…"), and it
-- would then need masking in every export forever. The category is
-- the whole reason the ledger keeps; anything more belongs in the
-- organization's incident record, not here.
--
-- The bytes / body remain in place until an operator runs the
-- confirmed purge command on the server (store.PurgeHiddenItems),
-- which removes the physical file, blanks the content columns
-- (storage_name = '' is the contract backup/check tooling reads:
-- a purged row references nothing on disk) and stamps purged_at.
-- The tombstone columns are never cleared.
--
-- Orphaned-case reassignment and attachment restore need no schema:
-- owner/sender/owner_user and attachments.deleted_at already exist,
-- and their history is the audit log.

ALTER TABLE submission_files ADD COLUMN hidden_at TEXT;
ALTER TABLE submission_files ADD COLUMN hidden_by INTEGER REFERENCES users (id);
ALTER TABLE submission_files ADD COLUMN hidden_reason_category TEXT NOT NULL DEFAULT ''
    CHECK (hidden_reason_category IN ('', 'personal_data', 'confidential', 'wrong_destination', 'other_sensitive'));
ALTER TABLE submission_files ADD COLUMN purged_at TEXT;

ALTER TABLE comments ADD COLUMN hidden_at TEXT;
ALTER TABLE comments ADD COLUMN hidden_by INTEGER REFERENCES users (id);
ALTER TABLE comments ADD COLUMN hidden_reason_category TEXT NOT NULL DEFAULT ''
    CHECK (hidden_reason_category IN ('', 'personal_data', 'confidential', 'wrong_destination', 'other_sensitive'));
ALTER TABLE comments ADD COLUMN purged_at TEXT;

CREATE INDEX idx_submission_files_hidden ON submission_files (hidden_at);
CREATE INDEX idx_comments_hidden ON comments (hidden_at);
