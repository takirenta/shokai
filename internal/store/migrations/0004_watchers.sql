-- Watchers （関係者， requirement C-09; design J-05): users who
-- follow a case and receive in-app notifications (N-01). A watcher
-- is a person, not an organization: they may belong to any
-- organization, including one that is neither the sender nor a
-- recipient of the case. Being a watcher grants read access to the
-- case (an extension of the U-03 visibility rule, see
-- internal/store/visibility.go) but no right to answer or to change
-- statuses.
CREATE TABLE case_watchers (
    case_id    INTEGER NOT NULL REFERENCES cases (id) ON DELETE CASCADE,
    user_id    INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    added_by   INTEGER REFERENCES users (id),
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    PRIMARY KEY (case_id, user_id)
);

CREATE INDEX idx_case_watchers_user ON case_watchers (user_id);
