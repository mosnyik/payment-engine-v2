package treasury

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/sirfi/payment-engine-v2/internal/platform/crypto"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

var (
	// ErrHDWalletNotInitialized means no platform seed is loaded
	// (HD_SEED_PHRASE_ENCRYPTED / HD_SEED_ENCRYPTION_KEY unset) — HD
	// (self-custody) addresses stay off until it is.
	ErrHDWalletNotInitialized = errors.New("treasury: hd wallet seed not initialized")
	// ErrInvalidMnemonic: not a valid BIP39 mnemonic.
	ErrInvalidMnemonic = errors.New("treasury: invalid BIP39 mnemonic")
)

// EncryptHDSeed validates mnemonic and encrypts it with encryptionKey in
// v1's iv:authTag:ciphertext format — the value for HD_SEED_PHRASE_ENCRYPTED
// (adminctl -init-wallet / -encrypt-seed).
func EncryptHDSeed(mnemonic string, encryptionKey []byte) (string, error) {
	mnemonic = normalizeMnemonic(mnemonic)
	if _, err := wallet.NewSeed(mnemonic); err != nil {
		return "", ErrInvalidMnemonic
	}
	aesgcm, err := crypto.NewAESGCM(encryptionKey)
	if err != nil {
		return "", fmt.Errorf("treasury: build seed encryptor: %w", err)
	}
	return aesgcm.EncryptV1(mnemonic)
}

// LoadHDWalletSeed decrypts the platform seed (HD_SEED_PHRASE_ENCRYPTED, v1
// format) with encryptionKey (HD_SEED_ENCRYPTION_KEY) and holds it in
// memory for the lifetime of the Store. The same key encrypts the parent
// mnemonics tenants hand us (treasury_hd_parents). Call once at startup;
// HD addresses and sweep signing are disabled until it succeeds.
func (s *Store) LoadHDWalletSeed(encrypted string, encryptionKey []byte) error {
	if strings.TrimSpace(encrypted) == "" {
		return ErrHDWalletNotInitialized
	}
	aesgcm, err := crypto.NewAESGCM(encryptionKey)
	if err != nil {
		return fmt.Errorf("treasury: build seed decryptor: %w", err)
	}
	mnemonic, err := aesgcm.DecryptV1(encrypted)
	if err != nil {
		return fmt.Errorf("treasury: decrypt HD_SEED_PHRASE_ENCRYPTED (wrong HD_SEED_ENCRYPTION_KEY?): %w", err)
	}
	seed, err := wallet.NewSeed(normalizeMnemonic(mnemonic))
	if err != nil {
		return fmt.Errorf("treasury: HD_SEED_PHRASE_ENCRYPTED does not hold a valid mnemonic: %w", err)
	}
	s.hd.mu.Lock()
	defer s.hd.mu.Unlock()
	s.seed = seed
	s.hd.cipher = aesgcm
	return nil
}

// HDWalletEnabled reports whether a platform seed is loaded.
func (s *Store) HDWalletEnabled() bool { return s.seed != nil }

// Close releases the Store's held resources — zeroes the decrypted
// platform seed and any cached tenant parent seeds.
func (s *Store) Close() {
	if s.seed != nil {
		s.seed.Close()
	}
	s.hd.mu.Lock()
	defer s.hd.mu.Unlock()
	for id, seed := range s.hd.parents {
		seed.Close()
		delete(s.hd.parents, id)
	}
}

func normalizeMnemonic(m string) string {
	return strings.ToLower(strings.Join(strings.Fields(m), " "))
}

// getOrAllocateTenantAccount returns tenantID's assigned HD account number
// (wallet.TenantAccountOffset and up — accounts 0/1 are reserved for
// platform-level deposit/gas-funding wallets, never assigned to a tenant),
// allocating one on first use and returning the same one on every later
// call. The tenant_id primary key on treasury_tenant_hd_accounts makes a
// concurrent double-allocation for the same tenant a harmless conflict —
// the loser just re-reads the winner's row.
func (s *Store) getOrAllocateTenantAccount(ctx context.Context, tenantID uuid.UUID) (uint32, error) {
	var account uint64
	err := s.pool.QueryRow(ctx,
		`SELECT account_index FROM treasury_tenant_hd_accounts WHERE tenant_id = $1`,
		tenantID,
	).Scan(&account)
	if err == nil {
		return uint32(account), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("treasury: get tenant hd account: %w", err)
	}

	err = s.pool.QueryRow(ctx,
		`INSERT INTO treasury_hd_account_counter (id, next_account_index) VALUES (1, 3)
		 ON CONFLICT (id) DO UPDATE SET next_account_index = treasury_hd_account_counter.next_account_index + 1
		 RETURNING next_account_index - 1`,
	).Scan(&account)
	if err != nil {
		return 0, fmt.Errorf("treasury: allocate tenant hd account counter: %w", err)
	}

	_, err = s.pool.Exec(ctx,
		`INSERT INTO treasury_tenant_hd_accounts (tenant_id, account_index) VALUES ($1, $2)`,
		tenantID, account,
	)
	if err != nil {
		if isUniqueViolation(err) {
			// Lost the race to a concurrent allocation for the same
			// tenant — the winner's row is authoritative, use it.
			return s.getOrAllocateTenantAccount(ctx, tenantID)
		}
		return 0, fmt.Errorf("treasury: persist tenant hd account: %w", err)
	}
	return uint32(account), nil
}

// allocateOrReuseAddress returns a deposit address for tenantID on chain:
// a currently-unreserved address already derived from the tenant's current
// parent when one exists (ARCHITECTURE.md §3: "Reuse per end-user"),
// otherwise a newly derived one. The parent is the mnemonic the tenant
// handed us when one is active (treasury_hd_parents), otherwise the
// tenant's own account under the platform seed. Concurrent callers can pick
// the same free address; the partial unique index on
// treasury_address_reservations(address) WHERE status = 'reserved' lets
// only one reserve it, and ReserveAddress retries the loser.
func (s *Store) allocateOrReuseAddress(ctx context.Context, tenantID uuid.UUID, chain wallet.Chain) (string, error) {
	if s.seed == nil {
		return "", ErrHDWalletNotInitialized
	}
	parentID, hasParent, err := s.activeHDParent(ctx, tenantID)
	if err != nil {
		return "", err
	}

	if addr, ok, err := s.findFreeDerivedAddress(ctx, tenantID, chain, parentID, hasParent); err != nil {
		return "", err
	} else if ok {
		return addr, nil
	}

	if hasParent {
		return s.deriveFromTenantParent(ctx, tenantID, parentID, chain)
	}

	tenantAccount, err := s.getOrAllocateTenantAccount(ctx, tenantID)
	if err != nil {
		return "", err
	}
	index, err := s.allocateNextIndex(ctx, tenantID, chain)
	if err != nil {
		return "", err
	}
	addr, err := wallet.DeriveAddressAtAccount(s.seed, chain, tenantAccount, index)
	if err != nil {
		return "", fmt.Errorf("treasury: derive address for %s index %d: %w", chain, index, err)
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO derived_addresses (chain, tenant_id, derivation_index, address) VALUES ($1, $2, $3, $4)`,
		string(chain), tenantID, index, addr,
	)
	if err != nil {
		return "", fmt.Errorf("treasury: persist derived address: %w", err)
	}
	return addr, nil
}

func (s *Store) deriveFromTenantParent(ctx context.Context, tenantID, parentID uuid.UUID, chain wallet.Chain) (string, error) {
	seed, err := s.parentSeed(ctx, parentID)
	if err != nil {
		return "", err
	}
	var next uint64
	if err := s.pool.QueryRow(ctx,
		`INSERT INTO treasury_hd_parent_indices (parent_id, chain, next_index) VALUES ($1, $2, 2)
		 ON CONFLICT (parent_id, chain) DO UPDATE SET
		   next_index = treasury_hd_parent_indices.next_index + 1,
		   updated_at = now()
		 RETURNING next_index - 1`,
		parentID, string(chain),
	).Scan(&next); err != nil {
		return "", fmt.Errorf("treasury: allocate parent index for %s: %w", chain, err)
	}
	index := uint32(next)
	addr, err := wallet.DeriveAddressAtAccount(seed, chain, tenantParentAccount, index)
	if err != nil {
		return "", fmt.Errorf("treasury: derive address for %s index %d: %w", chain, index, err)
	}
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO derived_addresses (chain, tenant_id, derivation_index, address, parent_id) VALUES ($1, $2, $3, $4, $5)`,
		string(chain), tenantID, index, addr, parentID,
	); err != nil {
		return "", fmt.Errorf("treasury: persist derived address: %w", err)
	}
	return addr, nil
}

func (s *Store) findFreeDerivedAddress(ctx context.Context, tenantID uuid.UUID, chain wallet.Chain, parentID uuid.UUID, hasParent bool) (string, bool, error) {
	var addr string
	err := s.pool.QueryRow(ctx,
		`SELECT da.address
		 FROM derived_addresses da
		 LEFT JOIN treasury_address_reservations r
		   ON r.address = da.address AND r.status = 'reserved'
		 WHERE da.chain = $1 AND da.tenant_id = $2 AND r.id IS NULL
		   AND (($3 AND da.parent_id = $4) OR (NOT $3 AND da.parent_id IS NULL))
		   -- Not while it still holds a previous session's money: unswept
		   -- deposits, or a sweep in flight. A sweep takes the address's
		   -- whole balance, so reusing it earlier would mix two sessions.
		   AND NOT EXISTS (
		     SELECT 1 FROM treasury_address_reservations pr
		     JOIN treasury_deposits d ON d.reservation_id = pr.id
		     WHERE pr.address = da.address AND d.status = 'confirmed' AND d.swept_at IS NULL)
		   AND NOT EXISTS (
		     SELECT 1 FROM treasury_address_reservations pr
		     JOIN treasury_sweeps sw ON sw.reservation_id = pr.id
		     WHERE pr.address = da.address AND sw.status IN ('pending', 'awaiting_gas', 'broadcast'))
		 ORDER BY da.derivation_index ASC
		 LIMIT 1`,
		string(chain), tenantID, hasParent, parentID,
	).Scan(&addr)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("treasury: find free derived address: %w", err)
	}
	return addr, true, nil
}

// allocateNextIndex atomically allocates and returns the next unused HD
// derivation index for tenantID on chain — a single INSERT ... ON
// CONFLICT statement, so no explicit row lock/transaction is needed at
// this call site.
func (s *Store) allocateNextIndex(ctx context.Context, tenantID uuid.UUID, chain wallet.Chain) (uint32, error) {
	var next uint64
	err := s.pool.QueryRow(ctx,
		`INSERT INTO hd_wallet_indices (chain, tenant_id, next_index) VALUES ($1, $2, 1)
		 ON CONFLICT (chain, tenant_id) DO UPDATE SET
		   next_index = hd_wallet_indices.next_index + 1,
		   updated_at = now()
		 RETURNING next_index - 1`,
		string(chain), tenantID,
	).Scan(&next)
	if err != nil {
		return 0, fmt.Errorf("treasury: allocate hd index for %s: %w", chain, err)
	}
	return uint32(next), nil
}

// selfCustodyProvider is the CollectionProvider adapter for HD-derived
// deposit addresses — registered under providerName "self_custody_wallet"
// (corridor.ProviderBinding.ProviderName), the same config-driven plugging
// mechanism the Busha adapter uses. Disabled until a seed has been loaded
// (see IsEnabled), so a misconfigured corridor binding fails closed rather
// than deriving from a nil seed.
type selfCustodyProvider struct {
	store *Store
}

func (p *selfCustodyProvider) Name() string    { return "self_custody_wallet" }
func (p *selfCustodyProvider) IsEnabled() bool { return p.store.HDWalletEnabled() }

// CustodyType is required by the CollectionProvider interface's shared
// shape (see providers.go) even though self-custody's actual custody
// classification is chain-independent — always self_custody.
func (p *selfCustodyProvider) CustodyType() CustodyType { return CustodyTypeSelf }

// ReserveAddress expects cryptoNetwork to be one of the wallet.Chain
// constants ("bitcoin"/"ethereum"/"bsc"/"tron") — the convention this
// package establishes for corridor.crypto_network on self-custody-bound
// corridors, since no other convention was already fixed elsewhere.
// Derives from the tenant's parent — the mnemonic they handed us, or their
// own account under the platform seed (see allocateOrReuseAddress) — never
// the platform-level accounts.
func (p *selfCustodyProvider) ReserveAddress(ctx context.Context, tenantID uuid.UUID, _, cryptoNetwork string) (ProviderAddress, error) {
	chain, _ := wallet.ChainForNetwork(cryptoNetwork)
	switch chain {
	case wallet.Bitcoin, wallet.Ethereum, wallet.BSC, wallet.Tron:
	default:
		return ProviderAddress{}, fmt.Errorf("treasury: unsupported self-custody chain %q", cryptoNetwork)
	}

	addr, err := p.store.allocateOrReuseAddress(ctx, tenantID, chain)
	if err != nil {
		return ProviderAddress{}, err
	}
	return ProviderAddress{Address: addr}, nil
}

func isUniqueViolation(err error) bool {
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState() == "23505"
	}
	return false
}
