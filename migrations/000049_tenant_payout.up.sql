-- Tenant payout (#10): when the crypto goes to the tenant — their own
-- wallet, or an HD address derived from the parent mnemonic they gave us
-- (swept to their parent wallet) — we never pay the fiat. The tenant pays
-- the recipient, pays us our spread like a merchant does, and reports the
-- outcome through POST /v2/sessions/{id}/payout.

-- 'tenant': frozen on the session when its deposit address is issued.
ALTER TABLE sessions DROP CONSTRAINT IF EXISTS sessions_collection_mode_check;
ALTER TABLE sessions ADD CONSTRAINT sessions_collection_mode_check
    CHECK (collection_mode IN ('platform', 'merchant', 'tenant'));

-- awaiting_tenant_payout: the tenant was told what to pay; it ends when
-- they report it paid (or ops complete it).
ALTER TABLE settlements DROP CONSTRAINT settlements_status_check;
ALTER TABLE settlements ADD CONSTRAINT settlements_status_check CHECK (status IN (
    'pending_dispatch','dispatching','settling','settled',
    'settlement_failed','awaiting_manual_payout','awaiting_merchant_payment',
    'awaiting_tenant_payout','reversed','reversal_resolved'));

-- reported_failed: the tenant reported a payout attempt as failed; the
-- settlement keeps waiting for a successful one.
ALTER TABLE settlement_attempts DROP CONSTRAINT settlement_attempts_status_check;
ALTER TABLE settlement_attempts ADD CONSTRAINT settlement_attempts_status_check CHECK (status IN (
    'dispatched','succeeded','failed_bucket1','failed_bucket2','failed_bucket3','failed_bucket4',
    'reported_failed'));
