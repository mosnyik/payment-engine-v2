-- Bitcoin replace-by-fee handling (v1→v2 port item #2).
--
-- treasury_tx_sightings: when the watcher first saw each transaction at an
--   address it polls. An unmined (mempool) transaction has no block time, so
--   the payment-window rule (deposit_matching.go) uses first_seen_at instead:
--   a transaction stuck in the mempool since an earlier session on the same
--   address was first seen then, so a later reservation can't claim it.
--
-- treasury_deposits 'replaced': the matched unmined transaction was replaced
--   (another transaction spent one of its inputs). The session goes to
--   deposit_review and ops give the verdict:
--     replaced_by_tx      the replacing transaction; no reservation may claim
--                         it on its own (see claimedTxRefs)
--     replacement_amount  what the replacement pays this address in this
--                         asset; NULL when it pays elsewhere — accept is
--                         refused then
--     review_verdict      ops decision: accepted (the reservation follows the
--                         replacement) or rejected (session rejected,
--                         reservation released)

CREATE TABLE treasury_tx_sightings (
    crypto_network TEXT        NOT NULL,
    address        TEXT        NOT NULL,
    tx_reference   TEXT        NOT NULL,
    first_seen_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (crypto_network, address, tx_reference)
);

ALTER TABLE treasury_deposits DROP CONSTRAINT treasury_deposits_status_check;
ALTER TABLE treasury_deposits ADD CONSTRAINT treasury_deposits_status_check
    CHECK (status IN ('pending', 'detected', 'confirmed', 'replaced'));

ALTER TABLE treasury_deposits
    ADD COLUMN replaced_by_tx     TEXT,
    ADD COLUMN replaced_at        TIMESTAMPTZ,
    ADD COLUMN replacement_amount NUMERIC(36, 18),
    ADD COLUMN review_verdict     TEXT CHECK (review_verdict IN ('accepted', 'rejected')),
    ADD COLUMN reviewed_by        UUID,
    ADD COLUMN review_reason      TEXT,
    ADD COLUMN reviewed_at        TIMESTAMPTZ;

CREATE INDEX treasury_deposits_replaced_by_tx ON treasury_deposits (crypto_network, replaced_by_tx)
    WHERE replaced_by_tx IS NOT NULL;

ALTER TABLE sessions DROP CONSTRAINT sessions_status_check;
ALTER TABLE sessions ADD CONSTRAINT sessions_status_check CHECK (status IN (
    'screening','compliance_hold','rejected','pending','expired',
    'deposit_detected','deposit_review','deposit_confirmed','settling','settled',
    'settlement_failed','reversed','reversal_resolved'));
