-- Saved filters （保存済みフィルタ， requirement S-01 as extended by
-- design J-04): a named set of case-list conditions that a user can
-- re-apply from the case list page. A filter is either personal
-- (shared = 0, visible only to its owner) or shared with the
-- owner's organization (shared = 1, visible to every user of that
-- organization). There is deliberately no query language (J-04
-- excludes JQL-like languages): params holds the case-list query
-- parameters serialized with url.Values.Encode().
CREATE TABLE saved_filters (
    id         INTEGER PRIMARY KEY,
    user_id    INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    org_id     INTEGER NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    name       TEXT NOT NULL,
    params     TEXT NOT NULL,
    shared     INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);

CREATE INDEX idx_saved_filters_user ON saved_filters (user_id);
CREATE INDEX idx_saved_filters_org ON saved_filters (org_id, shared);
