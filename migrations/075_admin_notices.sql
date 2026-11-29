-- Notices to the service administrator (docs/lunlun-bot-plan.md, защита п. 4, 7, 9):
-- their kind carries what they are about, so one is sent per subject.
ALTER TABLE bot_notices ALTER COLUMN kind TYPE VARCHAR(80);

-- The administrators' Telegram ids, from config (bot_api.admin_tg) at start:
-- notices to them are queued in the same transaction as the event.
CREATE TABLE IF NOT EXISTS service_admins (
    tg_user_id BIGINT PRIMARY KEY
);
