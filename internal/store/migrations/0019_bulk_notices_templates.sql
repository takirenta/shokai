-- Bulk work needs no schema (it is the same recipient statuses,
-- reminders and audit rows, written in one transaction). Common
-- notices and template marking do.
--
-- A common notice is a case-level comment marked as the
-- consolidating unit speaking to everyone. Reusing comments keeps
-- one visibility rule (everyone who can see the case, watchers
-- included), append-only history and 0018 accident hiding; the
-- store refuses a notice with a recipient, so the private Q&A
-- threads stay exactly as private as they were.
ALTER TABLE comments ADD COLUMN kind TEXT NOT NULL DEFAULT 'comment'
    CHECK (kind IN ('comment', 'notice'));

-- Case attachments: template / original / reference, and for
-- templates only, current or old. Existing rows become references:
-- the migration cannot know which old file was the form, and
-- guessing "current template" for a five-year-old request letter is
-- worse than asking the consolidating unit to classify it. Several
-- current templates may coexist, so there is deliberately no
-- uniqueness constraint. superseded_reason sits on the old row;
-- replaces_attachment_id on the replacement names what it
-- superseded. Bytes and storage names do not move, so backup and
-- check read exactly what they read before.
ALTER TABLE attachments ADD COLUMN kind TEXT NOT NULL DEFAULT 'reference'
    CHECK (kind IN ('template', 'original', 'reference'));
ALTER TABLE attachments ADD COLUMN template_state TEXT NOT NULL DEFAULT ''
    CHECK (template_state IN ('', 'current', 'old'));
ALTER TABLE attachments ADD COLUMN superseded_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE attachments ADD COLUMN replaces_attachment_id INTEGER REFERENCES attachments (id);

CREATE INDEX idx_attachments_case_kind ON attachments (case_id, kind, template_state);
