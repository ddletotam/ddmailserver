-- Autostop of the sign-up service (docs/lunlun-bot-plan.md): every recipient a
-- message could not be delivered to for good, per billing owner. It used to be
-- counted from the sender's Sent copies — deleting them reset the count, and a
-- message to 25 dead addresses counted once (review 2026-11-28).
CREATE TABLE IF NOT EXISTS send_failures (
    id         BIGSERIAL PRIMARY KEY,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, -- the billing owner
    address    VARCHAR(255) NOT NULL,
    reason     VARCHAR(32) NOT NULL,
    created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS send_failures_user ON send_failures (user_id, created_at);
