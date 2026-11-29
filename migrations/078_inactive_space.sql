-- Inactive free mailboxes (owner, 2026-11-29): after 12 months without any
-- sign-in the space is freed — attachments and original files of letters go,
-- the mailbox and the text of letters stay; files in lunlun.io are not
-- touched. Activity is counted from now for everyone.
ALTER TABLE users ADD COLUMN IF NOT EXISTS last_active_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN IF NOT EXISTS space_freed_at BIGINT NOT NULL DEFAULT 0;
UPDATE users SET last_active_at = (EXTRACT(EPOCH FROM now()) * 1000)::bigint WHERE last_active_at = 0;
