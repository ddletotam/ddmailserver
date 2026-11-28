-- Mailing lists, reports after the fact (docs/lunlun-bot-plan.md, «Рассылки»):
-- a letter's Message-ID ties a complaint (ARF, FBL of mail services) or a late
-- bounce (DSN to the VERP address list+b<id>@domain) to the delivery and its
-- subscriber.
ALTER TABLE list_deliveries ADD COLUMN IF NOT EXISTS message_id VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE list_deliveries ADD COLUMN IF NOT EXISTS complained_at BIGINT NOT NULL DEFAULT 0;
