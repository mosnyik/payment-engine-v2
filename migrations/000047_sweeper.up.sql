-- The sweeper (internal/treasury/sweep.go) now follows each sweep to the
-- chain: a deposit counts as swept only once the sweep transaction has
-- confirmed, a failed sweep is retried, and a token sweep waiting on a gas
-- top-up is picked up again once the top-up confirms.

-- 'awaiting_gas': a gas top-up was sent to the deposit address; the token
-- sweep itself goes out once that top-up has confirmed.
ALTER TABLE treasury_sweeps DROP CONSTRAINT IF EXISTS treasury_sweeps_status_check;
ALTER TABLE treasury_sweeps ADD CONSTRAINT treasury_sweeps_status_check
    CHECK (status IN ('pending', 'awaiting_gas', 'broadcast', 'confirmed', 'failed'));

ALTER TABLE treasury_sweeps
    ADD COLUMN chain        TEXT,
    ADD COLUMN attempt      INT NOT NULL DEFAULT 1,
    ADD COLUMN gas_tx_hash  TEXT,
    ADD COLUMN broadcast_at TIMESTAMPTZ,
    -- Failed because the gas-funding wallet couldn't pay a top-up: retried
    -- without using up attempts, and ops are paged once per streak.
    ADD COLUMN gas_wallet_low BOOLEAN NOT NULL DEFAULT false;

-- Rows from before this migration: the old code left a gas-deferred sweep
-- 'pending' forever and nothing ever came back to it. Close them so the
-- one-open-sweep rule below can hold; their deposits are still unswept, so
-- the sweeper picks them up again.
UPDATE treasury_sweeps
   SET status = 'failed', error = 'closed by migration 000047 (left pending by the old sweeper)', updated_at = now()
 WHERE status = 'pending';

-- Keep only the newest broadcast sweep per reservation open.
UPDATE treasury_sweeps s
   SET status = 'failed', error = 'closed by migration 000047 (superseded by a newer sweep)', updated_at = now()
 WHERE s.status = 'broadcast'
   AND EXISTS (SELECT 1 FROM treasury_sweeps n
                WHERE n.reservation_id = s.reservation_id AND n.status = 'broadcast'
                  AND (n.created_at, n.id) > (s.created_at, s.id));

-- At most one sweep of a reservation in flight at a time.
CREATE UNIQUE INDEX idx_treasury_sweeps_one_open
    ON treasury_sweeps (reservation_id)
    WHERE status IN ('pending', 'awaiting_gas', 'broadcast');

CREATE INDEX idx_treasury_sweeps_open_status
    ON treasury_sweeps (status)
    WHERE status IN ('pending', 'awaiting_gas', 'broadcast');

-- The sweep a deposit is being swept by. Set when a sweep starts, cleared if
-- it fails; swept_at is set only once that sweep has confirmed.
ALTER TABLE treasury_deposits ADD COLUMN sweep_id UUID REFERENCES treasury_sweeps(id);
CREATE INDEX idx_treasury_deposits_sweep_id ON treasury_deposits (sweep_id) WHERE sweep_id IS NOT NULL;
