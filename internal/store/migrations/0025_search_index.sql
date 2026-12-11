-- A derived substring index for the keyword search (store/filters.go).
--
-- 0021 said scanning the ledger was nothing at a few thousand cases,
-- and that was right at that size. Measured at the real long-run
-- scale the scale test now builds -- 20,000 cases, 400,000 recipient
-- rows, 400,000 external submission references, 20,000 templates --
-- one rare keyword took about 2.5 seconds, because every visible
-- case was asked, one by one, whether any of its twenty recipient
-- rows carried a matching filename. The indexes stopped each leg
-- scanning the database, but twenty thousand cases times twenty
-- recipients is the database.
--
-- So the keyword now starts from the text instead of from the cases:
-- one FTS5 trigram table per searched source, rowid = the source
-- row's id, maintained by triggers in the same transaction as the
-- ledger write. This is an index, not a second copy of the ledger to
-- believe:
--
--   * The tables are contentless (content='', contentless_delete=1,
--     which the bundled SQLite supports): trigrams only, no verbatim
--     copy of a title or filename.
--   * A trigram hit is only a candidate. The query re-checks every
--     candidate against the ledger row itself with the exact LIKE
--     conditions, the filename privacy legs and the outer visibility
--     scope, so the index can be stale, over-inclusive (its case
--     folding is wider than LIKE's ASCII-only folding) or plain
--     wrong about a row and still never show, count or confirm
--     anything the ledger would not. What a damaged index can do is
--     fail to offer a candidate, which is why `shokai check` compares
--     row counts against the sources and `shokai rebuild-search`
--     rebuilds the whole thing from the ledger.
--   * Only what the keyword already searched is indexed: case title,
--     UID (plus the masked-export candidate, which the exact re-check
--     accepts only while the series root is invisible), document
--     number, basis, description; organization current and former
--     names and paths; and filenames of live attachments and
--     unhidden submitted files and references. Comments, Q&A bodies,
--     submission notes, reference document numbers, locations,
--     hashes, labels and final uploaded files stay unindexed exactly
--     as they were unsearched, and a deleted or accident-hidden
--     filename leaves the index in the transaction that hides it.
--     (Trigrams of a name that was live can still sit in old backups
--     and in freed pages until overwritten, exactly like the ledger
--     row itself; hiding is not physical erasure, purge-hidden and
--     backup hygiene are.)
--   * Trigram needs three characters. A one- or two-character keyword
--     does not use these tables at all: the same candidate legs scan
--     each source table once with LIKE, which is one pass over the
--     references instead of one question per case.
--
-- The *_source views are the one definition of what each table
-- holds: the population below, the triggers, the rebuild and the
-- check counts all read them, so they cannot drift apart. Fields are
-- joined with a newline, a character no keyword can contain (the
-- query splits on whitespace), so no trigram spans two fields.
-- Visibility is deliberately not in here: who may see a row is a
-- question about recipients and watchers at query time, never a
-- property copied into an index.

CREATE VIEW search_case_source AS
SELECT c.id AS id,
       c.title || char(10)
       || (CASE WHEN c.cadence <> '' OR c.is_periodic <> 0
                OR COALESCE(c.series_id, 0) <> 0 OR COALESCE(c.previous_case_id, 0) <> 0
           THEN 'SHK-P' || COALESCE(NULLIF(c.series_id, 0), c.id) || '-' || printf('%06d', c.id)
           ELSE 'SHK-' || printf('%06d', c.id) END)
       || char(10)
       || (CASE WHEN COALESCE(c.series_id, 0) <> 0 AND c.series_id <> c.id
           THEN 'SHK-P' || c.id || '-' || printf('%06d', c.id) ELSE '' END)
       || char(10) || c.doc_number
       || char(10) || c.basis
       || char(10) || c.description AS text
FROM cases c;

CREATE VIEW search_organization_source AS
SELECT id, name || char(10) || path AS text FROM organizations;

CREATE VIEW search_organization_history_source AS
SELECT id, old_name || char(10) || old_path AS text
FROM organization_name_history;

CREATE VIEW search_attachment_source AS
SELECT id, file_name AS text FROM attachments WHERE deleted_at IS NULL;

CREATE VIEW search_submission_file_source AS
SELECT id, file_name AS text FROM submission_files WHERE hidden_at IS NULL;

CREATE VIEW search_submission_link_source AS
SELECT id, file_name AS text FROM submission_links WHERE hidden_at IS NULL;

CREATE VIEW search_final_link_source AS
SELECT id, file_name AS text FROM final_submission_links WHERE hidden_at IS NULL;

CREATE VIRTUAL TABLE search_case_fts USING fts5(
    text, tokenize = 'trigram', content = '', contentless_delete = 1);
CREATE VIRTUAL TABLE search_organization_fts USING fts5(
    text, tokenize = 'trigram', content = '', contentless_delete = 1);
CREATE VIRTUAL TABLE search_organization_history_fts USING fts5(
    text, tokenize = 'trigram', content = '', contentless_delete = 1);
CREATE VIRTUAL TABLE search_attachment_fts USING fts5(
    text, tokenize = 'trigram', content = '', contentless_delete = 1);
CREATE VIRTUAL TABLE search_submission_file_fts USING fts5(
    text, tokenize = 'trigram', content = '', contentless_delete = 1);
CREATE VIRTUAL TABLE search_submission_link_fts USING fts5(
    text, tokenize = 'trigram', content = '', contentless_delete = 1);
CREATE VIRTUAL TABLE search_final_link_fts USING fts5(
    text, tokenize = 'trigram', content = '', contentless_delete = 1);

INSERT INTO search_case_fts (rowid, text)
    SELECT id, text FROM search_case_source;
INSERT INTO search_organization_fts (rowid, text)
    SELECT id, text FROM search_organization_source;
INSERT INTO search_organization_history_fts (rowid, text)
    SELECT id, text FROM search_organization_history_source;
INSERT INTO search_attachment_fts (rowid, text)
    SELECT id, text FROM search_attachment_source;
INSERT INTO search_submission_file_fts (rowid, text)
    SELECT id, text FROM search_submission_file_source;
INSERT INTO search_submission_link_fts (rowid, text)
    SELECT id, text FROM search_submission_link_source;
INSERT INTO search_final_link_fts (rowid, text)
    SELECT id, text FROM search_final_link_source;

-- Triggers, not application code: every write path there is or will
-- be -- screens, CSV imports, restructuring, accident hiding, a
-- direct SQL repair -- keeps the index in step in its own
-- transaction, with no caller able to forget. Each update trigger
-- names the columns the source view reads (plus id); a status or
-- deadline change does no index work. Re-inserting from the view
-- means a row that just became hidden or deleted simply has no
-- source row to insert. Recipients, watchers and the
-- sender/consolidating pointers need no triggers: the query maps a
-- matched organization or file to cases through the ledger as it
-- stands.

CREATE TRIGGER search_case_insert AFTER INSERT ON cases BEGIN
    INSERT INTO search_case_fts (rowid, text)
        SELECT id, text FROM search_case_source WHERE id = NEW.id;
END;
CREATE TRIGGER search_case_update
AFTER UPDATE OF id, title, description, doc_number, basis, cadence,
    is_periodic, series_id, previous_case_id ON cases BEGIN
    DELETE FROM search_case_fts WHERE rowid = OLD.id;
    INSERT INTO search_case_fts (rowid, text)
        SELECT id, text FROM search_case_source WHERE id = NEW.id;
END;
CREATE TRIGGER search_case_delete AFTER DELETE ON cases BEGIN
    DELETE FROM search_case_fts WHERE rowid = OLD.id;
END;

CREATE TRIGGER search_organization_insert AFTER INSERT ON organizations BEGIN
    INSERT INTO search_organization_fts (rowid, text)
        SELECT id, text FROM search_organization_source WHERE id = NEW.id;
END;
CREATE TRIGGER search_organization_update
AFTER UPDATE OF id, name, path ON organizations BEGIN
    DELETE FROM search_organization_fts WHERE rowid = OLD.id;
    INSERT INTO search_organization_fts (rowid, text)
        SELECT id, text FROM search_organization_source WHERE id = NEW.id;
END;
CREATE TRIGGER search_organization_delete AFTER DELETE ON organizations BEGIN
    DELETE FROM search_organization_fts WHERE rowid = OLD.id;
END;

CREATE TRIGGER search_organization_history_insert
AFTER INSERT ON organization_name_history BEGIN
    INSERT INTO search_organization_history_fts (rowid, text)
        SELECT id, text FROM search_organization_history_source WHERE id = NEW.id;
END;
CREATE TRIGGER search_organization_history_update
AFTER UPDATE OF id, old_name, old_path ON organization_name_history BEGIN
    DELETE FROM search_organization_history_fts WHERE rowid = OLD.id;
    INSERT INTO search_organization_history_fts (rowid, text)
        SELECT id, text FROM search_organization_history_source WHERE id = NEW.id;
END;
CREATE TRIGGER search_organization_history_delete
AFTER DELETE ON organization_name_history BEGIN
    DELETE FROM search_organization_history_fts WHERE rowid = OLD.id;
END;

CREATE TRIGGER search_attachment_insert AFTER INSERT ON attachments BEGIN
    INSERT INTO search_attachment_fts (rowid, text)
        SELECT id, text FROM search_attachment_source WHERE id = NEW.id;
END;
CREATE TRIGGER search_attachment_update
AFTER UPDATE OF id, file_name, deleted_at ON attachments BEGIN
    DELETE FROM search_attachment_fts WHERE rowid = OLD.id;
    INSERT INTO search_attachment_fts (rowid, text)
        SELECT id, text FROM search_attachment_source WHERE id = NEW.id;
END;
CREATE TRIGGER search_attachment_delete AFTER DELETE ON attachments BEGIN
    DELETE FROM search_attachment_fts WHERE rowid = OLD.id;
END;

CREATE TRIGGER search_submission_file_insert AFTER INSERT ON submission_files BEGIN
    INSERT INTO search_submission_file_fts (rowid, text)
        SELECT id, text FROM search_submission_file_source WHERE id = NEW.id;
END;
CREATE TRIGGER search_submission_file_update
AFTER UPDATE OF id, file_name, hidden_at ON submission_files BEGIN
    DELETE FROM search_submission_file_fts WHERE rowid = OLD.id;
    INSERT INTO search_submission_file_fts (rowid, text)
        SELECT id, text FROM search_submission_file_source WHERE id = NEW.id;
END;
CREATE TRIGGER search_submission_file_delete AFTER DELETE ON submission_files BEGIN
    DELETE FROM search_submission_file_fts WHERE rowid = OLD.id;
END;

CREATE TRIGGER search_submission_link_insert AFTER INSERT ON submission_links BEGIN
    INSERT INTO search_submission_link_fts (rowid, text)
        SELECT id, text FROM search_submission_link_source WHERE id = NEW.id;
END;
CREATE TRIGGER search_submission_link_update
AFTER UPDATE OF id, file_name, hidden_at ON submission_links BEGIN
    DELETE FROM search_submission_link_fts WHERE rowid = OLD.id;
    INSERT INTO search_submission_link_fts (rowid, text)
        SELECT id, text FROM search_submission_link_source WHERE id = NEW.id;
END;
CREATE TRIGGER search_submission_link_delete AFTER DELETE ON submission_links BEGIN
    DELETE FROM search_submission_link_fts WHERE rowid = OLD.id;
END;

CREATE TRIGGER search_final_link_insert AFTER INSERT ON final_submission_links BEGIN
    INSERT INTO search_final_link_fts (rowid, text)
        SELECT id, text FROM search_final_link_source WHERE id = NEW.id;
END;
CREATE TRIGGER search_final_link_update
AFTER UPDATE OF id, file_name, hidden_at ON final_submission_links BEGIN
    DELETE FROM search_final_link_fts WHERE rowid = OLD.id;
    INSERT INTO search_final_link_fts (rowid, text)
        SELECT id, text FROM search_final_link_source WHERE id = NEW.id;
END;
CREATE TRIGGER search_final_link_delete AFTER DELETE ON final_submission_links BEGIN
    DELETE FROM search_final_link_fts WHERE rowid = OLD.id;
END;
