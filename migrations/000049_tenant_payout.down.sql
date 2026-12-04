-- Tenant-payout rows can't be represented after this; close them out
-- first so the constraints can be restored.
DELETE FROM settlement_attempts WHERE status = 'reported_failed';
ALTER TABLE settlement_attempts DROP CONSTRAINT settlement_attempts_status_check;
ALTER TABLE settlement_attempts ADD CONSTRAINT settlement_attempts_status_check CHECK (status IN (
    'dispatched','succeeded','failed_bucket1','failed_bucket2','failed_bucket3','failed_bucket4'));

UPDATE settlements SET status = 'awaiting_merchant_payment' WHERE status = 'awaiting_tenant_payout';
ALTER TABLE settlements DROP CONSTRAINT settlements_status_check;
ALTER TABLE settlements ADD CONSTRAINT settlements_status_check CHECK (status IN (
    'pending_dispatch','dispatching','settling','settled',
    'settlement_failed','awaiting_manual_payout','awaiting_merchant_payment',
    'reversed','reversal_resolved'));

UPDATE sessions SET collection_mode = 'merchant' WHERE collection_mode = 'tenant';
ALTER TABLE sessions DROP CONSTRAINT IF EXISTS sessions_collection_mode_check;
ALTER TABLE sessions ADD CONSTRAINT sessions_collection_mode_check
    CHECK (collection_mode IN ('platform', 'merchant'));
