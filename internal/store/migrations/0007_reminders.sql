-- Reminders （催促記録， requirements D-03).
--
-- One row per reminder action issued by the sending organization
-- against one recipient assignment. A reminder in phase 1 is an
-- in-system record only: no mail is sent (architecture doc —
-- メール送信はフェーズ1でやらない). The "mail" method value records
-- that the reminder was carried out by mail outside the system,
-- exactly as "phone" records a phone call; the system itself never
-- sends anything.
--
-- The recipient organization sees the count and the most recent
-- date on the case page; the full history is the audit log /
-- activity stream (the remind handler writes an audit entry per
-- reminder).
CREATE TABLE reminders (
    id            INTEGER PRIMARY KEY,
    assignment_id INTEGER NOT NULL REFERENCES case_recipients (id) ON DELETE CASCADE,
    reminded_by   INTEGER REFERENCES users (id),
    reminded_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    method        TEXT NOT NULL DEFAULT 'system'
                  CHECK (method IN ('phone', 'mail', 'system', 'other')),
    note          TEXT NOT NULL DEFAULT ''
);

CREATE INDEX idx_reminders_assignment ON reminders (assignment_id);
