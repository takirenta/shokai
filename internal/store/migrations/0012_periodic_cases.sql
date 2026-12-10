-- Annual / periodic inquiries.
--
-- previous_case_id is the durable chain (at most one next edition per
-- case, enforced by the unique index). series_id groups a chain for
-- history queries; it is the ID of the case that founded the series
-- and is NULL for an unlinked case. is_periodic is an explicit annual
-- marker: set when a next edition is created or editions are linked,
-- and editable afterwards. It deliberately is not a scheduler.
--
-- questions.previous_question_id records the exact source question
-- when a next edition is copied, so previous answers need not be
-- guessed from labels. Manually linked editions fall back to a
-- conservative position+label+type match in the store.

ALTER TABLE cases ADD COLUMN previous_case_id INTEGER REFERENCES cases (id);
ALTER TABLE cases ADD COLUMN series_id INTEGER;
ALTER TABLE cases ADD COLUMN is_periodic INTEGER NOT NULL DEFAULT 0;
ALTER TABLE questions ADD COLUMN previous_question_id INTEGER REFERENCES questions (id) ON DELETE SET NULL;

CREATE UNIQUE INDEX idx_cases_previous_case ON cases (previous_case_id)
    WHERE previous_case_id IS NOT NULL;
CREATE INDEX idx_cases_series ON cases (series_id);
