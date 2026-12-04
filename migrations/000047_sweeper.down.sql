DROP INDEX IF EXISTS idx_treasury_deposits_sweep_id;
ALTER TABLE treasury_deposits DROP COLUMN IF EXISTS sweep_id;

DROP INDEX IF EXISTS idx_treasury_sweeps_open_status;
DROP INDEX IF EXISTS idx_treasury_sweeps_one_open;

UPDATE treasury_sweeps SET status = 'pending' WHERE status = 'awaiting_gas';

ALTER TABLE treasury_sweeps
    DROP COLUMN IF EXISTS gas_wallet_low,
    DROP COLUMN IF EXISTS broadcast_at,
    DROP COLUMN IF EXISTS gas_tx_hash,
    DROP COLUMN IF EXISTS attempt,
    DROP COLUMN IF EXISTS chain;

ALTER TABLE treasury_sweeps DROP CONSTRAINT IF EXISTS treasury_sweeps_status_check;
ALTER TABLE treasury_sweeps ADD CONSTRAINT treasury_sweeps_status_check
    CHECK (status IN ('pending', 'broadcast', 'confirmed', 'failed'));
