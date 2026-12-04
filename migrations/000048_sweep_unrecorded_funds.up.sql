-- Late payments on our HD addresses: once a session expires its address is
-- no longer watched, so a payment sent after that is never recorded. A sweep
-- takes the address's whole balance, so it notices the difference between
-- that balance and the deposits we have on record, and ops are paged once
-- the sweep confirms (internal/treasury/sweep.go).

ALTER TABLE treasury_sweeps
    -- What the address held beyond the recorded deposits when the sweep
    -- went out (NULL: nothing beyond them).
    ADD COLUMN unrecorded_amount NUMERIC(36, 18),
    -- The native coin sent to the address as a gas top-up for this (token)
    -- sweep. What's left of it stays on the address, and a later native
    -- sweep of that address must not mistake it for a late payment.
    ADD COLUMN gas_top_up_amount NUMERIC(36, 18);
