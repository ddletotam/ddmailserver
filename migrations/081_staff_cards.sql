-- Staff directory of an organization (docs/corporate-plan.md, stage 2): a
-- card for each mailbox on the organization's domains, and what the mailbox
-- is — a person, a shared mailbox, a meeting room or a piece of equipment.
ALTER TABLE mailboxes ADD COLUMN IF NOT EXISTS type TEXT NOT NULL DEFAULT 'person';
ALTER TABLE mailboxes DROP CONSTRAINT IF EXISTS mailboxes_type_check;
ALTER TABLE mailboxes ADD CONSTRAINT mailboxes_type_check CHECK (type IN ('person', 'shared', 'room', 'equipment'));

-- A mailbox without a row has an empty card. The directory fills the card of
-- its own people (read-only in /admin then); other cards are the
-- administrator's. Who may see it is decided by mailboxes → domains →
-- organization, never by the card itself.
--
-- photo is kept here and not in avatar_cache: that cache is shared by the
-- whole server, and a staff photo is for the same organization only.
CREATE TABLE IF NOT EXISTS mailbox_cards (
    mailbox_id   BIGINT PRIMARY KEY REFERENCES mailboxes(id) ON DELETE CASCADE,
    full_name    TEXT NOT NULL DEFAULT '',
    job_title    TEXT NOT NULL DEFAULT '',
    department   TEXT NOT NULL DEFAULT '',
    phone        TEXT NOT NULL DEFAULT '',
    mobile       TEXT NOT NULL DEFAULT '',
    manager_id   BIGINT REFERENCES mailboxes(id) ON DELETE SET NULL,
    capacity     INTEGER NOT NULL DEFAULT 0,   -- rooms; 0 — not set
    floor        TEXT NOT NULL DEFAULT '',     -- rooms and equipment
    description  TEXT NOT NULL DEFAULT '',     -- not for people
    photo        BYTEA,
    photo_mime   TEXT NOT NULL DEFAULT '',
    photo_hash   TEXT NOT NULL DEFAULT '',     -- sha256; '' — no photo
    photo_source TEXT NOT NULL DEFAULT '' CHECK (photo_source IN ('', 'directory', 'admin', 'person')),
    updated_at   BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_mailbox_cards_manager ON mailbox_cards (manager_id) WHERE manager_id IS NOT NULL;

-- Mobile numbers in a directory are often private: colleagues see them only
-- if the organization says so.
ALTER TABLE organizations ADD COLUMN IF NOT EXISTS show_mobile BOOLEAN NOT NULL DEFAULT false;
