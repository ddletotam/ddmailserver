-- Mailing lists after the review of 2026-11-28 (docs/lunlun-bot-plan.md, «Рассылки»).
-- Confirmation letters are counted in a log of their own: counted from the
-- deliveries, deleting a list reset the count.
CREATE TABLE IF NOT EXISTS list_confirm_log (
    id         BIGSERIAL PRIMARY KEY,
    tg_user_id BIGINT NOT NULL,
    email      VARCHAR(255) NOT NULL,
    list_id    BIGINT NOT NULL,          -- no FK: the record outlives the list
    created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS list_confirm_log_tg ON list_confirm_log (tg_user_id, created_at);
CREATE INDEX IF NOT EXISTS list_confirm_log_email ON list_confirm_log (email, created_at);
CREATE INDEX IF NOT EXISTS list_confirm_log_list ON list_confirm_log (list_id, created_at);

-- Why a letter failed for good: gone — the address does not exist (the
-- subscriber is dropped); refused — the receiving server refused it (spam,
-- policy: the subscriber stays, the list may stop); broken — the letter
-- itself could not be put together.
ALTER TABLE list_deliveries ADD COLUMN IF NOT EXISTS fail_kind VARCHAR(12) NOT NULL DEFAULT '';
UPDATE list_deliveries SET fail_kind = 'gone' WHERE permanent AND fail_kind = '';
