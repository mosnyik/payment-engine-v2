ALTER TABLE derived_addresses DROP CONSTRAINT derived_addresses_chain_address_key;
ALTER TABLE derived_addresses ADD CONSTRAINT derived_addresses_address_key UNIQUE (address);
DROP INDEX IF EXISTS idx_derived_addresses_parent_index;
DROP INDEX IF EXISTS idx_derived_addresses_platform_index;
DELETE FROM derived_addresses WHERE parent_id IS NOT NULL;
ALTER TABLE derived_addresses ADD CONSTRAINT derived_addresses_chain_tenant_index_key UNIQUE (chain, tenant_id, derivation_index);
ALTER TABLE derived_addresses DROP COLUMN parent_id;

DROP TABLE treasury_hd_parent_indices;
DROP TABLE treasury_hd_parents;

CREATE TABLE sweep_destinations (
    chain               TEXT NOT NULL,
    crypto_asset        TEXT NOT NULL,
    destination_address TEXT NOT NULL,
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (chain, crypto_asset)
);

CREATE TABLE hd_wallet_seed (
    id                  SMALLINT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    mnemonic_ciphertext TEXT NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);
