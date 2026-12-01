-- Multiple Telegram ops chats (v1→v2 port item #3). A manual-payout alert
-- is posted to every configured chat, each with its own "Settlement
-- completed" button. The first press settles (ManualSettle's
-- compare-and-set refuses every later one); these rows let that press
-- clear the buttons on the alert in every chat, not just the one pressed.
CREATE TABLE settlement_telegram_messages (
    settlement_id UUID        NOT NULL REFERENCES settlements(id),
    chat_id       BIGINT      NOT NULL,
    message_id    BIGINT      NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (chat_id, message_id)
);

CREATE INDEX idx_settlement_telegram_messages_settlement ON settlement_telegram_messages (settlement_id);
