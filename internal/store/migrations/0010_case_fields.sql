-- Case fields (requirement C-02) and deadline management (D-05).
--
-- C-02: a case carries, besides title/summary/owner/deadline which
-- existed from the start, a legal/documentary basis （根拠）, a
-- document number （文書番号）, the issue date （発出日） and an
-- approver （承認者）.
--   * basis / doc_number are plain text set at creation and through
--     the case edit screen.
--   * sent_date is the date the inquiry was issued: entered by hand
--     when registering an incoming inquiry (it is the sender's issue
--     date), and stamped automatically when an outgoing case is
--     issued (created as sent, or draft -> sent) if left empty.
--   * approver_user_id names the user who approves the case's
--     answers （受照会フロー 3.2 工程4 決裁）. It is a named reference
--     only: the approval FLOW remains the existing status model
--     （決裁中）, no separate approval engine is introduced.
--
-- D-05: deadline changes always carry a reason and leave a history
-- row (deadline_changes) with the before/after deadlines and the
-- changer. Recipient-side extension requests （延長依頼， 3.2) are
-- recorded in extension_requests with a minimal state machine
-- (requested -> approved / rejected); approving one applies the
-- deadline change through the same history mechanism
-- (deadline_changes.source = 'extension_request' and
-- extension_request_id points back at the request).
--
-- Note: deadlines live on the case (there is no per-recipient
-- deadline in this schema, cf. R-04), so an approved extension
-- moves the case deadline as a whole.

ALTER TABLE cases ADD COLUMN basis TEXT NOT NULL DEFAULT '';
ALTER TABLE cases ADD COLUMN doc_number TEXT NOT NULL DEFAULT '';
ALTER TABLE cases ADD COLUMN sent_date TEXT;
ALTER TABLE cases ADD COLUMN approver_user_id INTEGER REFERENCES users (id);

CREATE TABLE extension_requests (
    id                 INTEGER PRIMARY KEY,
    case_id            INTEGER NOT NULL REFERENCES cases (id) ON DELETE CASCADE,
    case_recipient_id  INTEGER NOT NULL REFERENCES case_recipients (id) ON DELETE CASCADE,
    requested_by       INTEGER REFERENCES users (id),
    requested_deadline TEXT NOT NULL,
    reason             TEXT NOT NULL,
    status             TEXT NOT NULL DEFAULT 'requested'
                       CHECK (status IN ('requested', 'approved', 'rejected')),
    decided_by         INTEGER REFERENCES users (id),
    decision_note      TEXT NOT NULL DEFAULT '',
    decided_at         TEXT,
    created_at         TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

CREATE TABLE deadline_changes (
    id                   INTEGER PRIMARY KEY,
    case_id              INTEGER NOT NULL REFERENCES cases (id) ON DELETE CASCADE,
    old_deadline         TEXT NOT NULL DEFAULT '',
    new_deadline         TEXT NOT NULL DEFAULT '',
    changed_by           INTEGER REFERENCES users (id),
    reason               TEXT NOT NULL,
    source               TEXT NOT NULL DEFAULT 'direct'
                         CHECK (source IN ('direct', 'extension_request')),
    extension_request_id INTEGER REFERENCES extension_requests (id),
    created_at           TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

CREATE INDEX idx_deadline_changes_case ON deadline_changes (case_id);
CREATE INDEX idx_extension_requests_case ON extension_requests (case_id);
CREATE INDEX idx_extension_requests_recipient ON extension_requests (case_recipient_id);
