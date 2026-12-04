-- HD wallet foundation (#7a).
--
-- 1. The platform seed now comes from .env, the way v1 does it
--    (HD_SEED_PHRASE_ENCRYPTED + HD_SEED_ENCRYPTION_KEY), so the DB-stored
--    singleton is dropped. Refuse to drop a provisioned seed silently.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM hd_wallet_seed) THEN
        RAISE EXCEPTION 'hd_wallet_seed holds a provisioned seed: move it to HD_SEED_PHRASE_ENCRYPTED (adminctl -encrypt-seed) and delete the row before migrating';
    END IF;
END $$;
DROP TABLE hd_wallet_seed;

-- 2. Sweep destinations are no longer configured: a tenant-supplied parent
--    sweeps to its own main address, everything else to the platform's.
DROP TABLE sweep_destinations;

-- 3. A tenant can hand us a parent mnemonic; its deposit addresses are
--    then derived from it (m/purpose'/coin'/0'/0/i, i >= 1 — index 0 is the
--    parent's main address, where its sweeps go). Only the encrypted
--    mnemonic is stored; keys are re-derived when needed. Old parents are
--    kept (inactive) so addresses derived from them can still be swept.
CREATE TABLE treasury_hd_parents (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id           UUID NOT NULL REFERENCES tenants(id),
    mnemonic_ciphertext TEXT NOT NULL,
    -- The parent's Ethereum main address: identifies the mnemonic without
    -- storing anything secret, so one mnemonic can't serve two tenants.
    identity_address    TEXT NOT NULL,
    active              BOOLEAN NOT NULL DEFAULT true,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    retired_at          TIMESTAMPTZ
);
CREATE UNIQUE INDEX idx_treasury_hd_parents_active_tenant
    ON treasury_hd_parents (tenant_id) WHERE active;
CREATE UNIQUE INDEX idx_treasury_hd_parents_identity
    ON treasury_hd_parents (identity_address);

-- Next deposit index per (parent, chain); starts at 1 (0 is the main address).
CREATE TABLE treasury_hd_parent_indices (
    parent_id  UUID NOT NULL REFERENCES treasury_hd_parents(id),
    chain      TEXT NOT NULL,
    next_index BIGINT NOT NULL DEFAULT 1,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (parent_id, chain)
);

-- NULL parent_id = the tenant's branch of the platform seed.
ALTER TABLE derived_addresses ADD COLUMN parent_id UUID REFERENCES treasury_hd_parents(id);
ALTER TABLE derived_addresses DROP CONSTRAINT derived_addresses_chain_tenant_index_key;
CREATE UNIQUE INDEX idx_derived_addresses_platform_index
    ON derived_addresses (chain, tenant_id, derivation_index) WHERE parent_id IS NULL;
CREATE UNIQUE INDEX idx_derived_addresses_parent_index
    ON derived_addresses (parent_id, chain, derivation_index) WHERE parent_id IS NOT NULL;

-- Ethereum and BSC derive the same address for the same path, so an
-- address is unique per chain, not globally. (One open reservation per
-- address across chains is still enforced on treasury_address_reservations.)
ALTER TABLE derived_addresses DROP CONSTRAINT derived_addresses_address_key;
ALTER TABLE derived_addresses ADD CONSTRAINT derived_addresses_chain_address_key UNIQUE (chain, address);
