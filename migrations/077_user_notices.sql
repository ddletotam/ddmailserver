-- Service notices to a user in every channel (owner, 2026-11-29): the bot
-- (bot_notices), a letter into the user's own mailbox (mailed_at) and a banner
-- on the cabinet pages until dismissed (read_at).
CREATE TABLE IF NOT EXISTS user_notices (
    id         BIGSERIAL PRIMARY KEY,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind       VARCHAR(80) NOT NULL,
    text       TEXT NOT NULL,
    created_at BIGINT NOT NULL,
    read_at    BIGINT NOT NULL DEFAULT 0,
    mailed_at  BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS user_notices_unread ON user_notices (user_id) WHERE read_at = 0;
CREATE INDEX IF NOT EXISTS user_notices_unmailed ON user_notices (id) WHERE mailed_at = 0;
