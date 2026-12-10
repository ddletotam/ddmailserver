-- Organizations (docs/corporate-plan.md, stage 1.1): a company on this server.
-- It owns one or more hosted domains; their mailboxes are its staff. The
-- organization is the boundary of what its people see of each other (staff
-- directory, address book, free/busy, rooms, groups — later stages).
--
-- A domain belongs to at most one organization; organization_id NULL keeps a
-- domain the way it is today (an administrator's or a user's own domain).
-- An organization with domains cannot be deleted: its domains have to be
-- moved out or deleted first (ON DELETE RESTRICT).
CREATE TABLE IF NOT EXISTS organizations (
    id         BIGSERIAL PRIMARY KEY,
    name       TEXT NOT NULL,
    created_at BIGINT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS organizations_name_key ON organizations (lower(name));

ALTER TABLE domains ADD COLUMN IF NOT EXISTS organization_id BIGINT
    REFERENCES organizations(id) ON DELETE RESTRICT;
CREATE INDEX IF NOT EXISTS idx_domains_organization ON domains (organization_id) WHERE organization_id IS NOT NULL;

-- Organization administrator: an administrator account (is_admin) limited to
-- one organization. admin_org_id NULL — the server administrator, as before.
-- Deleting the organization deletes its administrators.
ALTER TABLE users ADD COLUMN IF NOT EXISTS admin_org_id BIGINT
    REFERENCES organizations(id) ON DELETE CASCADE;
ALTER TABLE users DROP CONSTRAINT IF EXISTS users_admin_org_check;
ALTER TABLE users ADD CONSTRAINT users_admin_org_check CHECK (admin_org_id IS NULL OR is_admin);

-- The audit log remembers which organization an action concerned, so an
-- organization administrator sees the actions on their organization only.
-- No foreign key: the log outlives the organization.
ALTER TABLE admin_audit_log ADD COLUMN IF NOT EXISTS organization_id BIGINT;
CREATE INDEX IF NOT EXISTS idx_admin_audit_log_org ON admin_audit_log (organization_id, created_at DESC)
    WHERE organization_id IS NOT NULL;
