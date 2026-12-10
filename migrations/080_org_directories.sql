-- Directory of an organization: Active Directory or another LDAP server
-- (docs/corporate-plan.md, stages 1.2–1.4). Staff sign in with the
-- directory's password; the server keeps the staff list in step with it.
CREATE TABLE IF NOT EXISTS org_directories (
    organization_id        BIGINT PRIMARY KEY REFERENCES organizations(id) ON DELETE CASCADE,
    kind                   TEXT NOT NULL CHECK (kind IN ('ad', 'ldap')),
    urls                   TEXT NOT NULL,              -- space-separated, tried in order
    start_tls              BOOLEAN NOT NULL DEFAULT false,
    ca_pem                 TEXT NOT NULL DEFAULT '',   -- empty — system roots
    bind_dn                TEXT NOT NULL,
    bind_password          TEXT NOT NULL DEFAULT '',   -- encrypted with the server key
    base_dn                TEXT NOT NULL,
    user_filter            TEXT NOT NULL,
    lockout_threshold      INTEGER NOT NULL DEFAULT 0, -- the directory's own policy; 0 — none
    lockout_window_minutes INTEGER NOT NULL DEFAULT 30,
    sync_interval_minutes  INTEGER NOT NULL DEFAULT 15,
    enabled                BOOLEAN NOT NULL DEFAULT false,
    last_sync_at           BIGINT,
    last_sync_ok           BOOLEAN,
    last_sync_error        TEXT NOT NULL DEFAULT '',
    created_at             BIGINT NOT NULL,
    updated_at             BIGINT NOT NULL
);

-- A member of staff is an ordinary user whose mailbox on the organization's
-- domain is their own (mailboxes.user_id, no principal) — so the address
-- signs in on the web, in the apps and on every protocol. dir_guid
-- (objectGUID / entryUUID) ties the user to the directory entry: a changed
-- address or a moved entry is still the same person.
--
-- dir_login: the second sign-in name (AD userPrincipalName), lower case,
-- kept only when its domain is one of the organization's.
-- dir_blocked: the directory says no (disabled, left the group, deleted) —
-- separate from is_banned, which is the administrator's.
ALTER TABLE users ADD COLUMN IF NOT EXISTS dir_org_id  BIGINT REFERENCES organizations(id) ON DELETE SET NULL;
ALTER TABLE users ADD COLUMN IF NOT EXISTS dir_guid    TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS dir_dn      TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS dir_login   TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS dir_blocked BOOLEAN NOT NULL DEFAULT false;
CREATE UNIQUE INDEX IF NOT EXISTS users_dir_guid_key ON users (dir_org_id, dir_guid) WHERE dir_org_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_users_dir_login ON users (dir_login) WHERE dir_login <> '';

-- What each synchronization did, for the organization's administrators.
CREATE TABLE IF NOT EXISTS directory_sync_log (
    id              BIGSERIAL PRIMARY KEY,
    organization_id BIGINT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    started_at      BIGINT NOT NULL,
    finished_at     BIGINT NOT NULL,
    ok              BOOLEAN NOT NULL,
    found           INTEGER NOT NULL DEFAULT 0,
    added           INTEGER NOT NULL DEFAULT 0,
    updated         INTEGER NOT NULL DEFAULT 0,
    blocked         INTEGER NOT NULL DEFAULT 0,
    unblocked       INTEGER NOT NULL DEFAULT 0,
    error           TEXT NOT NULL DEFAULT '',
    details         TEXT NOT NULL DEFAULT ''   -- one line per person/problem
);
CREATE INDEX IF NOT EXISTS idx_directory_sync_log_org ON directory_sync_log (organization_id, started_at DESC);
