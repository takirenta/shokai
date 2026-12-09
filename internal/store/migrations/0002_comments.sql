-- Comments on cases. Together with the audit log they form the
-- issue-style activity stream on the case detail page.
CREATE TABLE comments (
    id             INTEGER PRIMARY KEY,
    case_id        INTEGER NOT NULL REFERENCES cases (id) ON DELETE CASCADE,
    author_user_id INTEGER REFERENCES users (id),
    body           TEXT NOT NULL,
    created_at     TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

CREATE INDEX idx_comments_case ON comments (case_id);
