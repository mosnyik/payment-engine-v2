ALTER TABLE treasury_sweeps
    DROP COLUMN IF EXISTS gas_top_up_amount,
    DROP COLUMN IF EXISTS unrecorded_amount;
