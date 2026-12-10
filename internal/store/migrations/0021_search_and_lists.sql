-- Search and lists at five-year scale. Indexes only: no search
-- table, no full-text index, no copied text to keep in step or to
-- leak from. The keyword is one visibility-scoped query over the
-- ledger rows themselves (store/filters.go), so a renamed unit, a
-- deleted attachment or a hidden submitted file is right in search
-- the moment it is right in the ledger.
--
-- Scale this is for: a few thousand cases and about a hundred
-- thousand recipient rows in one SQLite file. Scanning the cases
-- table for a partial keyword is nothing at that size; what must
-- not happen is a recipient, file or watcher scan per case. The
-- unique (case_id, org_id) and the case-first indexes already
-- cover the per-case legs; these cover the directions that were
-- missing.

-- A unit's recipient rows without naming the case first: the list's
-- recipient-case set, handover and restructuring previews.
CREATE INDEX idx_recipients_org_case ON case_recipients (org_id, case_id);
-- The progress buckets and the status legs of the dashboard and
-- list conditions, read per case.
CREATE INDEX idx_recipients_case_status ON case_recipients (case_id, status);
-- One person's assigned rows (my cases, handover).
CREATE INDEX idx_recipients_assignee ON case_recipients (assigned_user_id, case_id);

-- The visibility scope names sender and consolidating unit; only
-- the consolidating unit had an index (0013). Owner-person lookups
-- are the list's 担当者 filter and the dashboard's my-cases leg.
CREATE INDEX idx_cases_sender_org ON cases (sender_org_id);
CREATE INDEX idx_cases_owner_user ON cases (owner_user_id, status);
-- Open-only, status and deadline-period narrowing.
CREATE INDEX idx_cases_status_deadline ON cases (status, deadline);

-- Filename legs of the keyword: a case's live attachments, and a
-- submission's files that are not accident-hidden.
CREATE INDEX idx_attachments_case_live ON attachments (case_id, deleted_at);
CREATE INDEX idx_submission_files_live ON submission_files (submission_id, hidden_at);
