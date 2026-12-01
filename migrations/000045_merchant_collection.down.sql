DROP TRIGGER IF EXISTS treasury_reservation_created ON treasury_address_reservations;
DROP FUNCTION IF EXISTS notify_treasury_reservation_created();

DROP TABLE IF EXISTS whatsapp_inbound_messages;

DROP INDEX IF EXISTS idx_settlements_merchant_whatsapp_message;
ALTER TABLE settlements
    DROP COLUMN IF EXISTS merchant_whatsapp_message_id,
    DROP COLUMN IF EXISTS merchant_profit_estimated,
    DROP COLUMN IF EXISTS merchant_profit_amount;

ALTER TABLE settlements DROP CONSTRAINT settlements_status_check;
ALTER TABLE settlements ADD CONSTRAINT settlements_status_check CHECK (status IN (
    'pending_dispatch','dispatching','settling','settled',
    'settlement_failed','awaiting_manual_payout','reversed','reversal_resolved'));

DROP INDEX IF EXISTS idx_sessions_merchant_open;
ALTER TABLE sessions DROP COLUMN IF EXISTS collection_mode;
ALTER TABLE tenants DROP COLUMN IF EXISTS whatsapp_phone;
DROP TABLE IF EXISTS treasury_tenant_collection_modes;
