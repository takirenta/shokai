-- Assignment Q&A threads (requirement M-02) and in-app
-- notifications (requirement N-01).
--
-- 1. comments gains case_recipient_id:
--      NULL     = a case-level comment (M-01), visible to everyone
--                 who can see the case.
--      non-NULL = a post in the Q&A thread of that one recipient
--                 assignment (M-02, the 疑義照会 back-and-forth
--                 between the sender organization and that single
--                 recipient organization). Thread posts carry the
--                 case_id as well, so a case's whole conversation
--                 stays queryable in one table.
--    Comments remain append-only (M-03): there is still no update
--    or delete path; corrections are new posts.
--
-- 2. notifications: one row per (user, event). Notification rules
--    are fixed by N-01 (no per-user settings), so the table stores
--    only what the header indicator and the notifications page
--    need: who, which case, what kind, a one-line summary, and the
--    read flag. is_read flips only by the user's explicit action
--    (opening the notification or "mark all read") — merely
--    viewing a case never clears a notification.

ALTER TABLE comments ADD COLUMN case_recipient_id INTEGER
    REFERENCES case_recipients (id) ON DELETE CASCADE;

CREATE INDEX idx_comments_recipient ON comments (case_recipient_id);

CREATE TABLE notifications (
    id         INTEGER PRIMARY KEY,
    user_id    INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    case_id    INTEGER REFERENCES cases (id) ON DELETE CASCADE,
    kind       TEXT NOT NULL,
    body       TEXT NOT NULL DEFAULT '',
    is_read    INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

CREATE INDEX idx_notifications_user ON notifications (user_id, is_read, id);
