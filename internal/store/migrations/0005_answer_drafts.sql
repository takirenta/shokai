-- Draft answers (requirements Q-06, Q-07, U-03).
--
-- Two changes:
--   1. answers gains a draft_value column. The model is:
--        value       = the formally submitted value. This is the
--                      only value the sending organization, other
--                      recipients and watchers may ever see.
--        draft_value = the answering organization's working value.
--                      NULL means "no draft in progress"; any
--                      non-NULL value (including '') is a live
--                      draft, visible only to the answering
--                      organization's own users.
--      Submitting promotes draft_value into value and clears the
--      draft, so after a 差し戻し the previously submitted values
--      stay visible to the sender while the recipient reworks
--      them as a new, hidden draft.
--   2. case_recipients.status gains 'drafting' （作成中）: set when
--      a recipient saves its first draft, cleared on submission.
--
-- SQLite cannot alter a CHECK constraint in place, so
-- case_recipients is rebuilt. answers references case_recipients,
-- and DROP TABLE performs an implicit DELETE that would cascade
-- into answers; to stay safe with foreign_keys ON, answers is
-- rebuilt first (dropping it harms nothing — nothing references
-- answers), then the old case_recipients can be dropped while
-- answers_new points at case_recipients_new. The final RENAMEs
-- rewrite the foreign key in answers to the new table name.

CREATE TABLE case_recipients_new (
    id               INTEGER PRIMARY KEY,
    case_id          INTEGER NOT NULL REFERENCES cases (id) ON DELETE CASCADE,
    org_id           INTEGER NOT NULL REFERENCES organizations (id),
    assigned_user_id INTEGER REFERENCES users (id),
    status           TEXT NOT NULL DEFAULT 'not_sent'
                     CHECK (status IN ('not_sent', 'sent', 'drafting', 'answered', 'reviewing', 'returned', 'done')),
    responded_at     TEXT,
    created_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    updated_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    UNIQUE (case_id, org_id)
);

INSERT INTO case_recipients_new (id, case_id, org_id, assigned_user_id, status, responded_at, created_at, updated_at)
SELECT id, case_id, org_id, assigned_user_id, status, responded_at, created_at, updated_at
FROM case_recipients;

CREATE TABLE answers_new (
    id                INTEGER PRIMARY KEY,
    case_recipient_id INTEGER NOT NULL REFERENCES case_recipients_new (id) ON DELETE CASCADE,
    question_id       INTEGER NOT NULL REFERENCES questions (id) ON DELETE CASCADE,
    value             TEXT NOT NULL DEFAULT '',
    draft_value       TEXT,
    updated_at        TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    UNIQUE (case_recipient_id, question_id)
);

INSERT INTO answers_new (id, case_recipient_id, question_id, value, draft_value, updated_at)
SELECT id, case_recipient_id, question_id, value, NULL, updated_at
FROM answers;

DROP TABLE answers;
DROP TABLE case_recipients;

ALTER TABLE case_recipients_new RENAME TO case_recipients;
ALTER TABLE answers_new RENAME TO answers;

CREATE INDEX idx_recipients_case ON case_recipients (case_id);
CREATE INDEX idx_answers_recipient ON answers (case_recipient_id);
