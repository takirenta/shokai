-- Question definition model completion (requirements Q-01, Q-02,
-- Q-03).
--
-- Q-01 adds three question types to the four that existed (text /
-- number / select / free):
--   amount       金額： integer yen; commas are accepted on input
--                and normalized away when the answer is saved
--   date         日付： a real calendar date, stored "YYYY-MM-DD"
--   select_multi 複数選択： any number of the defined options; the
--                stored answer joins the chosen options with
--                newlines, the same separator options use
-- （表形式 stays out of scope: Q-01 marks it 任意， and calculated
-- questions, Q-04, are 任意 as well.)
--
-- Q-02 adds per-question definition settings:
--   min_value / max_value  入力値の範囲 (number and amount; stored
--                          as plain numeric text, '' = no bound).
--                          Enforced on submission only, like the
--                          rest of Q-05 — drafts are never blocked.
--   help_text              補足説明（記入要領）, shown under the
--                          question on the answer form.
--   example                記入例， shown as the input's
--                          placeholder / example text.
--   unit                   単位 (number only; amount's unit is
--                          fixed to 円 and is not stored here).
--   decimal_places         小数桁数 (number only): -1 = no
--                          constraint, 0 = integers only, N = at
--                          most N digits after the decimal point.
--
-- Q-03 adds section: the グルーピング（見出し・セクション） a
-- question belongs to. Questions render grouped under their
-- section heading in sort (position) order; '' = ungrouped.
-- Position ordering itself already existed.
--
-- SQLite cannot widen the type CHECK constraint in place, so the
-- questions table is rebuilt. answers references questions, and
-- DROP TABLE performs an implicit DELETE that would cascade into
-- answers; following the 0005 pattern, answers is rebuilt first
-- (dropping it harms nothing — nothing references answers), then
-- the old questions can be dropped while answers_new points at
-- questions_new. The final RENAMEs rewrite the foreign key in
-- answers to the new table name.

CREATE TABLE questions_new (
    id             INTEGER PRIMARY KEY,
    case_id        INTEGER NOT NULL REFERENCES cases (id) ON DELETE CASCADE,
    position       INTEGER NOT NULL,
    label          TEXT NOT NULL,
    type           TEXT NOT NULL CHECK (type IN ('text', 'number', 'amount', 'select', 'select_multi', 'date', 'free')),
    options        TEXT NOT NULL DEFAULT '', -- newline-separated, for select / select_multi
    required       INTEGER NOT NULL DEFAULT 0,
    section        TEXT NOT NULL DEFAULT '',
    help_text      TEXT NOT NULL DEFAULT '',
    example        TEXT NOT NULL DEFAULT '',
    unit           TEXT NOT NULL DEFAULT '',
    decimal_places INTEGER NOT NULL DEFAULT -1, -- -1 = unconstrained (number only)
    min_value      TEXT NOT NULL DEFAULT '',    -- '' = no lower bound (number / amount)
    max_value      TEXT NOT NULL DEFAULT ''     -- '' = no upper bound (number / amount)
);

INSERT INTO questions_new (id, case_id, position, label, type, options, required)
SELECT id, case_id, position, label, type, options, required
FROM questions;

CREATE TABLE answers_new (
    id                INTEGER PRIMARY KEY,
    case_recipient_id INTEGER NOT NULL REFERENCES case_recipients (id) ON DELETE CASCADE,
    question_id       INTEGER NOT NULL REFERENCES questions_new (id) ON DELETE CASCADE,
    value             TEXT NOT NULL DEFAULT '',
    draft_value       TEXT,
    updated_at        TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    UNIQUE (case_recipient_id, question_id)
);

INSERT INTO answers_new (id, case_recipient_id, question_id, value, draft_value, updated_at)
SELECT id, case_recipient_id, question_id, value, draft_value, updated_at
FROM answers;

DROP TABLE answers;
DROP TABLE questions;

ALTER TABLE questions_new RENAME TO questions;
ALTER TABLE answers_new RENAME TO answers;

CREATE INDEX idx_questions_case ON questions (case_id);
CREATE INDEX idx_answers_recipient ON answers (case_recipient_id);
