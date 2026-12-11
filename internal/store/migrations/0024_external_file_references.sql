-- Correct the file model to the real office: Shokai is the ledger.
--
-- Excel creates the file, the existing approval system approves and
-- already stores it, and mail / shared folders / a national system
-- carry it. Making every department upload a second copy to Shokai
-- duplicates the authoritative bytes and the work. New cases are
-- therefore file_handoff='reference': submission and final-submission
-- bytes are rejected, and the ledger records route, document number
-- and/or location, filename, size and a client-declared SHA-256 when
-- available. 'upload' is the explicit exception for a case or
-- organization without a suitable existing route; it may record
-- external references too. Direct form input is unchanged.
--
-- Existing data is neither deleted nor reinterpreted as verified:
--   * a file case that already holds submission/final bytes, or had
--     links_allowed=0 (its stated policy was uploaded files only),
--     becomes upload, so stored files and that policy keep working;
--   * other existing file cases become reference;
--   * form responses are unaffected. A form case that already holds
--     final-submission bytes becomes upload only so that existing
--     final-file path is not stranded.
-- links_allowed stays for export/database compatibility, but it no
-- longer decides policy: external references are the standard and
-- an upload exception may use them as well.
--
-- The old link tables keep their names and rows and grow into
-- external references. A legacy UNC/file location was a shared
-- folder; a legacy web location does not say which system it was, so
-- it stays honestly 'other'. No hash is invented: a legacy link is
-- 内容未固定. Reference metadata can itself be sensitive (filename,
-- document number, location, note), so submitted/final references
-- get the same accident-hiding tombstone as uploaded files. Case
-- attachments already have logical deletion.
--
-- Attachments with storage_name='' and a route are external template
-- / original / reference rows. Uploaded attachments keep route=''.

ALTER TABLE cases ADD COLUMN file_handoff TEXT NOT NULL DEFAULT 'reference'
    CHECK (file_handoff IN ('reference', 'upload'));

UPDATE cases SET file_handoff = 'upload'
WHERE
    (response_method = 'file' AND (
        links_allowed = 0
        OR EXISTS (
            SELECT 1 FROM submission_files f
            JOIN submissions s ON s.id = f.submission_id
            JOIN case_recipients r ON r.id = s.case_recipient_id
            WHERE r.case_id = cases.id AND f.storage_name <> '')
        OR EXISTS (
            SELECT 1 FROM final_submission_files f
            JOIN final_submissions v ON v.id = f.final_submission_id
            WHERE v.case_id = cases.id AND f.storage_name <> '')
    ))
    OR (response_method = 'form' AND EXISTS (
        SELECT 1 FROM final_submission_files f
        JOIN final_submissions v ON v.id = f.final_submission_id
        WHERE v.case_id = cases.id AND f.storage_name <> ''));

ALTER TABLE submission_links ADD COLUMN route TEXT NOT NULL DEFAULT 'other'
    CHECK (route IN ('approval_system', 'email', 'shared_folder', 'national_system', 'other'));
ALTER TABLE submission_links ADD COLUMN document_number TEXT NOT NULL DEFAULT '';
ALTER TABLE submission_links ADD COLUMN file_name TEXT NOT NULL DEFAULT '';
ALTER TABLE submission_links ADD COLUMN size INTEGER NOT NULL DEFAULT 0 CHECK (size >= 0);
ALTER TABLE submission_links ADD COLUMN sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE submission_links ADD COLUMN note TEXT NOT NULL DEFAULT '';
ALTER TABLE submission_links ADD COLUMN hidden_at TEXT;
ALTER TABLE submission_links ADD COLUMN hidden_by INTEGER REFERENCES users (id);
ALTER TABLE submission_links ADD COLUMN hidden_reason_category TEXT NOT NULL DEFAULT ''
    CHECK (hidden_reason_category IN ('', 'personal_data', 'confidential', 'wrong_destination', 'other_sensitive'));
ALTER TABLE submission_links ADD COLUMN purged_at TEXT;

ALTER TABLE final_submission_links ADD COLUMN route TEXT NOT NULL DEFAULT 'other'
    CHECK (route IN ('approval_system', 'email', 'shared_folder', 'national_system', 'other'));
ALTER TABLE final_submission_links ADD COLUMN document_number TEXT NOT NULL DEFAULT '';
ALTER TABLE final_submission_links ADD COLUMN file_name TEXT NOT NULL DEFAULT '';
ALTER TABLE final_submission_links ADD COLUMN size INTEGER NOT NULL DEFAULT 0 CHECK (size >= 0);
ALTER TABLE final_submission_links ADD COLUMN sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE final_submission_links ADD COLUMN note TEXT NOT NULL DEFAULT '';
ALTER TABLE final_submission_links ADD COLUMN hidden_at TEXT;
ALTER TABLE final_submission_links ADD COLUMN hidden_by INTEGER REFERENCES users (id);
ALTER TABLE final_submission_links ADD COLUMN hidden_reason_category TEXT NOT NULL DEFAULT ''
    CHECK (hidden_reason_category IN ('', 'personal_data', 'confidential', 'wrong_destination', 'other_sensitive'));
ALTER TABLE final_submission_links ADD COLUMN purged_at TEXT;

-- In SQLite string literals a backslash is ordinary: '\\' below is
-- the two-character UNC prefix.
UPDATE submission_links SET route = 'shared_folder'
WHERE substr(location, 1, 2) = '\\' OR lower(substr(location, 1, 5)) = 'file:';
UPDATE final_submission_links SET route = 'shared_folder'
WHERE substr(location, 1, 2) = '\\' OR lower(substr(location, 1, 5)) = 'file:';

ALTER TABLE attachments ADD COLUMN route TEXT NOT NULL DEFAULT ''
    CHECK (route IN ('', 'approval_system', 'email', 'shared_folder', 'national_system', 'other'));
ALTER TABLE attachments ADD COLUMN document_number TEXT NOT NULL DEFAULT '';
ALTER TABLE attachments ADD COLUMN location TEXT NOT NULL DEFAULT '';
ALTER TABLE attachments ADD COLUMN note TEXT NOT NULL DEFAULT '';
ALTER TABLE attachments ADD COLUMN label TEXT NOT NULL DEFAULT '';

-- Real volume is more than one inquiry a day, accumulated for years.
-- These are the child-row and worklist directions the larger ledger
-- reads; keyword legs must start from a case/recipient/submission,
-- never scan every reference.
CREATE INDEX idx_submission_links_live ON submission_links (submission_id, hidden_at, file_name);
CREATE INDEX idx_final_files_submission ON final_submission_files (final_submission_id, hidden_at);
CREATE INDEX idx_final_links_submission ON final_submission_links (final_submission_id, hidden_at, file_name);
CREATE INDEX idx_recipients_org_status_case ON case_recipients (org_id, status, case_id);
CREATE INDEX idx_cases_owner_org_status ON cases (owner_org_id, status, deadline);

CREATE INDEX idx_attachments_case_live_name ON attachments (case_id, deleted_at, file_name);
CREATE INDEX idx_submission_files_live_name ON submission_files (submission_id, hidden_at, file_name);
