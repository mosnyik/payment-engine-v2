-- Merchant collection (v1 0d5f4ee / 8d91d18): a tenant can have an asset's
-- deposits paid straight into its own wallet (treasury_tenant_custom_wallets)
-- instead of an address we control. We never hold that crypto, so the
-- recipient is not paid from our float: the tenant is told on WhatsApp to pay
-- the recipient and our spread, and ops mark it completed once both land.

-- Per tenant, per asset. An asset not listed uses the corridor's own
-- collection bindings ('platform').
CREATE TABLE treasury_tenant_collection_modes (
    tenant_id    UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    crypto_asset TEXT NOT NULL,
    mode         TEXT NOT NULL CHECK (mode IN ('platform', 'merchant')),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, crypto_asset)
);

-- Where merchant settlement instructions go (country code included).
ALTER TABLE tenants ADD COLUMN whatsapp_phone TEXT NOT NULL DEFAULT '';

-- Frozen when the deposit address is issued: 'merchant' means the crypto
-- went to the tenant's own wallet.
ALTER TABLE sessions ADD COLUMN collection_mode TEXT NOT NULL DEFAULT 'platform'
    CHECK (collection_mode IN ('platform', 'merchant'));

-- The address-in-use check for merchant wallets (one open session per
-- wallet address + asset).
CREATE INDEX idx_sessions_merchant_open ON sessions (crypto_asset, status)
    WHERE collection_mode = 'merchant';

-- awaiting_merchant_payment: the instruction went to the merchant; ops mark
-- it completed once the recipient and our profit are both paid.
ALTER TABLE settlements DROP CONSTRAINT settlements_status_check;
ALTER TABLE settlements ADD CONSTRAINT settlements_status_check CHECK (status IN (
    'pending_dispatch','dispatching','settling','settled',
    'settlement_failed','awaiting_manual_payout','awaiting_merchant_payment',
    'reversed','reversal_resolved'));

ALTER TABLE settlements
    ADD COLUMN merchant_profit_amount NUMERIC(36,18),
    ADD COLUMN merchant_profit_estimated BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN merchant_whatsapp_message_id TEXT;

-- A merchant's quoted reply carries our message id.
CREATE INDEX idx_settlements_merchant_whatsapp_message ON settlements (merchant_whatsapp_message_id)
    WHERE merchant_whatsapp_message_id IS NOT NULL;

-- Inbound WhatsApp message ids already forwarded to Telegram (Meta
-- redelivers on timeouts and errors).
CREATE TABLE whatsapp_inbound_messages (
    message_id  TEXT PRIMARY KEY,
    received_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Wakes the deposit watcher (cmd/watcher) the moment an address is issued.
CREATE FUNCTION notify_treasury_reservation_created() RETURNS trigger AS $$
BEGIN
    PERFORM pg_notify('treasury_reservation_created', NEW.id::text);
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER treasury_reservation_created
    AFTER INSERT ON treasury_address_reservations
    FOR EACH ROW EXECUTE FUNCTION notify_treasury_reservation_created();
