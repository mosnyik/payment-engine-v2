ALTER TABLE sessions DROP CONSTRAINT sessions_status_check;
ALTER TABLE sessions ADD CONSTRAINT sessions_status_check CHECK (status IN (
    'screening','compliance_hold','rejected','pending','expired',
    'deposit_detected','deposit_confirmed','settling','settled',
    'settlement_failed','reversed','reversal_resolved'));

DROP INDEX IF EXISTS treasury_deposits_replaced_by_tx;
ALTER TABLE treasury_deposits
    DROP COLUMN IF EXISTS replaced_by_tx,
    DROP COLUMN IF EXISTS replaced_at,
    DROP COLUMN IF EXISTS replacement_amount,
    DROP COLUMN IF EXISTS review_verdict,
    DROP COLUMN IF EXISTS reviewed_by,
    DROP COLUMN IF EXISTS review_reason,
    DROP COLUMN IF EXISTS reviewed_at;

ALTER TABLE treasury_deposits DROP CONSTRAINT treasury_deposits_status_check;
ALTER TABLE treasury_deposits ADD CONSTRAINT treasury_deposits_status_check
    CHECK (status IN ('pending', 'detected', 'confirmed'));

DROP TABLE IF EXISTS treasury_tx_sightings;
