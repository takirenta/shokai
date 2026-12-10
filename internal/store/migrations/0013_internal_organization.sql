-- Internal-first Phase 1.
--
-- One installation serves one own organization. Internal units form a
-- hierarchy and hold login accounts; external organizations are only a
-- counterparty master. Existing organizations with accounts stay
-- internal so nobody is locked out, while account-less organizations
-- become external. Existing outgoing cases addressed only to those
-- external records become external outgoing records; incoming cases
-- become external incoming cases. owner_org_id is the consolidating
-- internal unit (the sender for internal/external-outgoing cases).
-- path is a denormalized display path maintained by the store.

ALTER TABLE organizations ADD COLUMN kind TEXT NOT NULL DEFAULT 'internal'
    CHECK (kind IN ('internal', 'external'));
ALTER TABLE organizations ADD COLUMN parent_id INTEGER REFERENCES organizations (id);
ALTER TABLE organizations ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0;
ALTER TABLE organizations ADD COLUMN active INTEGER NOT NULL DEFAULT 1;
ALTER TABLE organizations ADD COLUMN path TEXT NOT NULL DEFAULT '';

UPDATE organizations SET path = name;
UPDATE organizations SET kind = 'external'
WHERE NOT EXISTS (SELECT 1 FROM users u WHERE u.org_id = organizations.id);

ALTER TABLE cases ADD COLUMN kind TEXT NOT NULL DEFAULT 'internal'
    CHECK (kind IN ('internal', 'external_incoming', 'external_outgoing'));
ALTER TABLE cases ADD COLUMN owner_org_id INTEGER REFERENCES organizations (id);
ALTER TABLE cases ADD COLUMN internal_deadline TEXT;

UPDATE cases SET kind = 'external_incoming' WHERE direction = 'incoming';
UPDATE cases SET kind = 'external_outgoing'
WHERE direction = 'outgoing'
  AND EXISTS (SELECT 1 FROM case_recipients r WHERE r.case_id = cases.id)
  AND NOT EXISTS (
      SELECT 1 FROM case_recipients r
      JOIN organizations o ON o.id = r.org_id
      WHERE r.case_id = cases.id AND o.kind = 'internal');

UPDATE cases SET owner_org_id = sender_org_id WHERE direction = 'outgoing';
UPDATE cases SET owner_org_id = COALESCE(
    (SELECT u.org_id FROM users u WHERE u.id = cases.owner_user_id),
    (SELECT r.org_id FROM case_recipients r WHERE r.case_id = cases.id ORDER BY r.id LIMIT 1),
    sender_org_id)
WHERE direction = 'incoming';

CREATE INDEX idx_organizations_kind_parent ON organizations (kind, parent_id, sort_order);
CREATE INDEX idx_cases_kind ON cases (kind);
CREATE INDEX idx_cases_owner_org ON cases (owner_org_id);
