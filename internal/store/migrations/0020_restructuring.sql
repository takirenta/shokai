-- Restructuring and next-edition carry-over.
--
-- A deactivated internal unit may name one successor unit. This is
-- a formal pointer chosen by an administrator, not a merge and not
-- inherited visibility: closed cases and resolved recipient rows
-- keep naming the unit that did the work, and the successor gains
-- a case only when the restructuring preview explicitly transfers
-- that open work. There is deliberately no successor for external
-- counterparties (an address-book row does not hold work).
ALTER TABLE organizations ADD COLUMN successor_org_id INTEGER
    REFERENCES organizations (id);
ALTER TABLE organizations ADD COLUMN activated_at TEXT;
ALTER TABLE organizations ADD COLUMN deactivated_at TEXT;

-- Existing rows: creation is the only activation time known, and
-- no deactivation time is invented for a row already inactive.
-- Next-edition "new since the previous edition" warnings therefore
-- stay honest for migrated data and exact from now on.
UPDATE organizations SET activated_at = created_at WHERE active = 1;

-- Former names are rows, not a text blob, so a later search can
-- join them without parsing display strings. old_path keeps the
-- hierarchy as it read at the rename (a renamed parent changes
-- every descendant's current path, but only the renamed row gets
-- a history row; descendants were not renamed). new_name is kept
-- so one row explains itself in an export even after later renames.
CREATE TABLE organization_name_history (
    id         INTEGER PRIMARY KEY,
    org_id     INTEGER NOT NULL REFERENCES organizations (id),
    old_name   TEXT NOT NULL,
    old_path   TEXT NOT NULL DEFAULT '',
    new_name   TEXT NOT NULL,
    changed_by INTEGER REFERENCES users (id),
    changed_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);
CREATE INDEX idx_org_name_history_org
    ON organization_name_history (org_id, changed_at, id);
CREATE INDEX idx_org_name_history_old_name
    ON organization_name_history (old_name);

-- Next-edition templates, assignees and watchers need no schema:
-- they are ordinary rows of the new case. Template bytes are copied
-- under the new case with a fresh storage name, so backup, check,
-- accident handling and deletion keep one row owning one file.
