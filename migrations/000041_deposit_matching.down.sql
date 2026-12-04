DROP INDEX IF EXISTS treasury_deposits_network_tx_key;
ALTER TABLE treasury_deposits DROP COLUMN IF EXISTS block_time;
ALTER TABLE treasury_deposits DROP COLUMN IF EXISTS crypto_network;
ALTER TABLE treasury_address_reservations DROP COLUMN IF EXISTS expected_amount;
