-- Retention review, legal/administrative hold and archive.
--
-- Deliberately one explicit review date and at most one active hold
-- per case, not a retention-policy engine: the organization's own
-- rules decide the date, Shokai only records it and lists what is
-- due. Archive is a state beside the workflow status (a closed case
-- stays closed), never deletion: there is no physical case deletion
-- in the web UI. Transitions and their audit rows are written by
-- store/retention.go in one transaction; a released hold's reason
-- stays in the raw audit row while the active columns clear.

ALTER TABLE cases ADD COLUMN retention_review_date TEXT
    CHECK (retention_review_date IS NULL OR retention_review_date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]');
ALTER TABLE cases ADD COLUMN hold_kind TEXT NOT NULL DEFAULT ''
    CHECK (hold_kind IN ('', 'legal', 'administrative'));
ALTER TABLE cases ADD COLUMN hold_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE cases ADD COLUMN hold_placed_by INTEGER REFERENCES users (id);
ALTER TABLE cases ADD COLUMN hold_placed_at TEXT;
ALTER TABLE cases ADD COLUMN archived_at TEXT;
ALTER TABLE cases ADD COLUMN archived_by INTEGER REFERENCES users (id);

CREATE INDEX idx_cases_archived ON cases (archived_at);
CREATE INDEX idx_cases_retention_review ON cases (retention_review_date, archived_at);
