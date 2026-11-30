-- Per-transaction deposit matching (port of v1 e8262e1). Deposit addresses
-- are reused across reservations (tenant-provided wallets always are; HD
-- addresses come back after release), so the watcher must decide which
-- single on-chain transaction belongs to which reservation:
--   expected_amount: the crypto amount the session asked for, used to rank
--     candidate transactions. NULL for providers that don't receive a quote
--     and for reservations made before this migration.
--   crypto_network + the unique index: one on-chain transaction can be
--     claimed by at most one reservation, ever.
--   block_time: when the matched transaction was mined, for audit of the
--     payment-window rule (it must be mined after the reservation was made).

ALTER TABLE treasury_address_reservations ADD COLUMN expected_amount NUMERIC(36, 18);

ALTER TABLE treasury_deposits ADD COLUMN crypto_network TEXT;
UPDATE treasury_deposits d SET crypto_network = r.crypto_network
  FROM treasury_address_reservations r WHERE r.id = d.reservation_id;
ALTER TABLE treasury_deposits ALTER COLUMN crypto_network SET NOT NULL;

ALTER TABLE treasury_deposits ADD COLUMN block_time TIMESTAMPTZ;

-- Refuse to proceed if the old matching already attached one transaction
-- to several reservations: those rows need a human decision (which session
-- really owned the payment), not a silent delete.
DO $$
DECLARE dup_count INTEGER;
BEGIN
  SELECT count(*) INTO dup_count FROM (
    SELECT 1 FROM treasury_deposits GROUP BY crypto_network, tx_reference HAVING count(*) > 1
  ) dups;
  IF dup_count > 0 THEN
    RAISE EXCEPTION 'treasury_deposits has % transaction(s) recorded against more than one reservation; resolve them before applying 000041 (SELECT crypto_network, tx_reference, array_agg(reservation_id) FROM treasury_deposits GROUP BY 1, 2 HAVING count(*) > 1)', dup_count;
  END IF;
END $$;

CREATE UNIQUE INDEX treasury_deposits_network_tx_key ON treasury_deposits (crypto_network, tx_reference);
