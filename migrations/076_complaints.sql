-- Complaints («это спам») on ordinary mail of the sign-up service users, from
-- mail services' feedback loops (ARF): found by Message-ID, counted toward
-- the autostop (send_failures, reason 'complaint').
CREATE INDEX IF NOT EXISTS outbox_messages_message_id ON outbox_messages (message_id) WHERE message_id <> '';
