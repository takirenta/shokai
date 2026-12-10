-- Account operations: last successful login, and one recorded
-- contact set for an external counterparty.
--
-- users.last_login_at is NULL until the first successful real login.
-- Nothing backfills it from sessions or the audit log: an old account
-- whose last login was never recorded honestly reads as unknown,
-- rather than acquiring an invented date at upgrade time.
--
-- The contact columns live on organizations because external
-- counterparties already live there, but they are a record only:
-- one contact (person / department / email / phone), no login
-- account, and Shokai sends nothing to the address. Internal units
-- leave them empty; the web layer writes them only for external rows.

ALTER TABLE users ADD COLUMN last_login_at TEXT;

ALTER TABLE organizations ADD COLUMN contact_name TEXT NOT NULL DEFAULT '';
ALTER TABLE organizations ADD COLUMN contact_department TEXT NOT NULL DEFAULT '';
ALTER TABLE organizations ADD COLUMN contact_email TEXT NOT NULL DEFAULT '';
ALTER TABLE organizations ADD COLUMN contact_phone TEXT NOT NULL DEFAULT '';
