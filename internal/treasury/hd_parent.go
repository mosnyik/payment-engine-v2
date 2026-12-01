package treasury

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/sirfi/payment-engine-v2/internal/platform/crypto"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// HD parents. Every address we derive comes from a parent:
//
//   - a mnemonic the tenant handed us (treasury_hd_parents, stored encrypted
//     with HD_SEED_ENCRYPTION_KEY): addresses are m/purpose'/coin'/0'/0/i
//     for i >= 1, and index 0 — the first address any wallet app shows for
//     that mnemonic — is where their sweeps go;
//   - otherwise the tenant's own account under the platform seed
//     (treasury_tenant_hd_accounts), whose sweeps go to the platform's main
//     address (platform seed, account 0, index 0).
//
// Only parents are stored; an address's key is re-derived when needed, as
// in v1. A tenant whose deposits go to their own collection wallet never
// reaches this code.

const (
	HDParentSourcePlatform = "platform"
	HDParentSourceTenant   = "tenant_supplied"

	// tenantParentAccount is the BIP44 account used under a tenant-supplied
	// mnemonic — the standard first account, so the tenant's own wallet
	// app shows the same addresses.
	tenantParentAccount = 0
	// platformMainAccount holds the platform's main address (index 0):
	// where sweeps of platform-branch addresses go.
	platformMainAccount = 0

	maxHDReserveAttempts = 5
)

var (
	ErrTenantNotFound = errors.New("treasury: tenant not found")
	// ErrHDParentInUse: the mnemonic is already another tenant's parent, or
	// is the platform seed itself.
	ErrHDParentInUse = errors.New("treasury: this mnemonic is already in use as a parent")
)

var hdChains = []wallet.Chain{wallet.Bitcoin, wallet.Ethereum, wallet.BSC, wallet.Tron}

type hdState struct {
	mu      sync.Mutex
	cipher  *crypto.AESGCM
	parents map[uuid.UUID]*wallet.Seed
}

// HDParentView describes a tenant's parent without anything secret.
type HDParentView struct {
	Source string     // HDParentSourcePlatform or HDParentSourceTenant
	SetAt  *time.Time // when the tenant's mnemonic was set; nil for platform
	// SweepAddresses is where sweeps of this tenant's addresses go, per
	// chain: the parent's main address.
	SweepAddresses map[wallet.Chain]string
}

// PlatformHDWallet describes the platform seed's fixed addresses.
type PlatformHDWallet struct {
	MainAddresses map[wallet.Chain]string // sweep destination for platform-branch addresses
	GasAddresses  map[wallet.Chain]string // funds gas top-ups for token sweeps
}

// GetPlatformHDWallet returns the platform's main and gas addresses.
func (s *Store) GetPlatformHDWallet() (*PlatformHDWallet, error) {
	if !s.HDWalletEnabled() {
		return nil, ErrHDWalletNotInitialized
	}
	out := &PlatformHDWallet{MainAddresses: map[wallet.Chain]string{}, GasAddresses: map[wallet.Chain]string{}}
	for _, chain := range hdChains {
		main, err := wallet.DeriveAddressAtAccount(s.seed, chain, platformMainAccount, 0)
		if err != nil {
			return nil, err
		}
		gasKey, err := s.seed.DeriveGasFundingPrivateKey(chain)
		if err != nil {
			return nil, err
		}
		gas, err := wallet.DeriveAddressFromKey(gasKey, chain)
		if err != nil {
			return nil, err
		}
		out.MainAddresses[chain], out.GasAddresses[chain] = main, gas
	}
	return out, nil
}

// GetTenantHDParent reports which parent tenantID's addresses come from and
// where their sweeps go.
func (s *Store) GetTenantHDParent(ctx context.Context, tenantID uuid.UUID) (*HDParentView, error) {
	if !s.HDWalletEnabled() {
		return nil, ErrHDWalletNotInitialized
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tenants WHERE id = $1)`, tenantID).Scan(&exists); err != nil {
		return nil, fmt.Errorf("treasury: load tenant: %w", err)
	}
	if !exists {
		return nil, ErrTenantNotFound
	}

	var parentID uuid.UUID
	var setAt time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT id, created_at FROM treasury_hd_parents WHERE tenant_id = $1 AND active`, tenantID,
	).Scan(&parentID, &setAt)
	if errors.Is(err, pgx.ErrNoRows) {
		platform, err := s.GetPlatformHDWallet()
		if err != nil {
			return nil, err
		}
		return &HDParentView{Source: HDParentSourcePlatform, SweepAddresses: platform.MainAddresses}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("treasury: load hd parent: %w", err)
	}
	seed, err := s.parentSeed(ctx, parentID)
	if err != nil {
		return nil, err
	}
	view := &HDParentView{Source: HDParentSourceTenant, SetAt: &setAt, SweepAddresses: map[wallet.Chain]string{}}
	for _, chain := range hdChains {
		addr, err := wallet.DeriveAddressAtAccount(seed, chain, tenantParentAccount, 0)
		if err != nil {
			return nil, err
		}
		view.SweepAddresses[chain] = addr
	}
	return view, nil
}

// SetTenantHDParent makes mnemonic tenantID's parent: new deposit addresses
// are derived from it and their sweeps go to its main address. A previous
// parent is kept (inactive) so the addresses derived from it can still be
// swept; setting an earlier parent again reactivates it. Only the encrypted
// mnemonic is stored.
func (s *Store) SetTenantHDParent(ctx context.Context, tenantID uuid.UUID, mnemonic string) (*HDParentView, error) {
	if !s.HDWalletEnabled() {
		return nil, ErrHDWalletNotInitialized
	}
	mnemonic = normalizeMnemonic(mnemonic)
	seed, err := wallet.NewSeed(mnemonic)
	if err != nil {
		return nil, ErrInvalidMnemonic
	}
	identity, err := wallet.DeriveAddressAtAccount(seed, wallet.Ethereum, tenantParentAccount, 0)
	seed.Close()
	if err != nil {
		return nil, err
	}
	platformIdentity, err := wallet.DeriveAddressAtAccount(s.seed, wallet.Ethereum, platformMainAccount, 0)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(identity, platformIdentity) {
		return nil, ErrHDParentInUse
	}
	s.hd.mu.Lock()
	cipher := s.hd.cipher
	s.hd.mu.Unlock()
	if cipher == nil {
		return nil, ErrHDWalletNotInitialized
	}
	ciphertext, err := cipher.EncryptV1(mnemonic)
	if err != nil {
		return nil, fmt.Errorf("treasury: encrypt parent: %w", err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("treasury: set hd parent: %w", err)
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("treasury: lock tenant: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrTenantNotFound
	}

	var existingID, owner uuid.UUID
	var existingActive bool
	err = tx.QueryRow(ctx,
		`SELECT id, tenant_id, active FROM treasury_hd_parents WHERE identity_address = $1`, identity,
	).Scan(&existingID, &owner, &existingActive)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if _, err := tx.Exec(ctx,
			`UPDATE treasury_hd_parents SET active = false, retired_at = now() WHERE tenant_id = $1 AND active`, tenantID,
		); err != nil {
			return nil, fmt.Errorf("treasury: retire hd parent: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO treasury_hd_parents (tenant_id, mnemonic_ciphertext, identity_address) VALUES ($1, $2, $3)`,
			tenantID, ciphertext, identity,
		); err != nil {
			if isUniqueViolation(err) {
				return nil, ErrHDParentInUse
			}
			return nil, fmt.Errorf("treasury: store hd parent: %w", err)
		}
	case err != nil:
		return nil, fmt.Errorf("treasury: look up hd parent: %w", err)
	case owner != tenantID:
		return nil, ErrHDParentInUse
	case !existingActive:
		if _, err := tx.Exec(ctx,
			`UPDATE treasury_hd_parents SET active = false, retired_at = now() WHERE tenant_id = $1 AND active`, tenantID,
		); err != nil {
			return nil, fmt.Errorf("treasury: retire hd parent: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE treasury_hd_parents SET active = true, retired_at = NULL, created_at = now() WHERE id = $1`, existingID,
		); err != nil {
			return nil, fmt.Errorf("treasury: reactivate hd parent: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("treasury: set hd parent: %w", err)
	}
	return s.GetTenantHDParent(ctx, tenantID)
}

// ClearTenantHDParent puts tenantID back on its branch of the platform
// seed. The retired parent stays stored for its existing addresses.
func (s *Store) ClearTenantHDParent(ctx context.Context, tenantID uuid.UUID) (*HDParentView, error) {
	if !s.HDWalletEnabled() {
		return nil, ErrHDWalletNotInitialized
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE treasury_hd_parents SET active = false, retired_at = now() WHERE tenant_id = $1 AND active`, tenantID,
	); err != nil {
		return nil, fmt.Errorf("treasury: clear hd parent: %w", err)
	}
	return s.GetTenantHDParent(ctx, tenantID)
}

func (s *Store) activeHDParent(ctx context.Context, tenantID uuid.UUID) (uuid.UUID, bool, error) {
	var id uuid.UUID
	err := s.pool.QueryRow(ctx,
		`SELECT id FROM treasury_hd_parents WHERE tenant_id = $1 AND active`, tenantID,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, fmt.Errorf("treasury: load hd parent: %w", err)
	}
	return id, true, nil
}

// parentSeed decrypts (once, then caches) a tenant-supplied parent. It
// fails closed if the decrypted mnemonic isn't the one the row was stored
// for.
func (s *Store) parentSeed(ctx context.Context, parentID uuid.UUID) (*wallet.Seed, error) {
	s.hd.mu.Lock()
	defer s.hd.mu.Unlock()
	if seed, ok := s.hd.parents[parentID]; ok {
		return seed, nil
	}
	if s.hd.cipher == nil {
		return nil, ErrHDWalletNotInitialized
	}
	var ciphertext, identity string
	if err := s.pool.QueryRow(ctx,
		`SELECT mnemonic_ciphertext, identity_address FROM treasury_hd_parents WHERE id = $1`, parentID,
	).Scan(&ciphertext, &identity); err != nil {
		return nil, fmt.Errorf("treasury: load hd parent %s: %w", parentID, err)
	}
	mnemonic, err := s.hd.cipher.DecryptV1(ciphertext)
	if err != nil {
		return nil, fmt.Errorf("treasury: decrypt hd parent %s: %w", parentID, err)
	}
	seed, err := wallet.NewSeed(mnemonic)
	if err != nil {
		return nil, fmt.Errorf("treasury: hd parent %s: %w", parentID, err)
	}
	got, err := wallet.DeriveAddressAtAccount(seed, wallet.Ethereum, tenantParentAccount, 0)
	if err != nil || !strings.EqualFold(got, identity) {
		seed.Close()
		return nil, fmt.Errorf("treasury: hd parent %s does not match its stored identity", parentID)
	}
	if s.hd.parents == nil {
		s.hd.parents = map[uuid.UUID]*wallet.Seed{}
	}
	s.hd.parents[parentID] = seed
	return seed, nil
}

// derivedAddressOrigin is where one derived address came from.
type derivedAddressOrigin struct {
	index    uint32
	parentID *uuid.UUID // nil: tenant's branch of the platform seed
	account  *int64     // the tenant's platform account, when parentID is nil
}

func (s *Store) originOf(ctx context.Context, chain wallet.Chain, address string) (*derivedAddressOrigin, error) {
	var o derivedAddressOrigin
	var index int64
	err := s.pool.QueryRow(ctx,
		`SELECT da.derivation_index, da.parent_id, a.account_index
		 FROM derived_addresses da
		 LEFT JOIN treasury_tenant_hd_accounts a ON a.tenant_id = da.tenant_id
		 WHERE da.chain = $1 AND da.address = $2`,
		string(chain), address,
	).Scan(&index, &o.parentID, &o.account)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("treasury: %s %s is not an address we derived", chain, address)
	}
	if err != nil {
		return nil, fmt.Errorf("treasury: look up derived address: %w", err)
	}
	o.index = uint32(index)
	if o.parentID == nil && o.account == nil {
		return nil, fmt.Errorf("treasury: %s %s has no tenant HD account", chain, address)
	}
	return &o, nil
}

func (s *Store) seedFor(ctx context.Context, o *derivedAddressOrigin) (*wallet.Seed, uint32, error) {
	if s.seed == nil {
		return nil, 0, ErrHDWalletNotInitialized
	}
	if o.parentID != nil {
		seed, err := s.parentSeed(ctx, *o.parentID)
		return seed, tenantParentAccount, err
	}
	return s.seed, uint32(*o.account), nil
}

// privateKeyForAddress re-derives the private key of an address we derived,
// from its own parent and index — the one path sweeps sign with. It fails
// closed unless the key really belongs to address.
func (s *Store) privateKeyForAddress(ctx context.Context, chain wallet.Chain, address string) (*btcec.PrivateKey, error) {
	o, err := s.originOf(ctx, chain, address)
	if err != nil {
		return nil, err
	}
	seed, account, err := s.seedFor(ctx, o)
	if err != nil {
		return nil, err
	}
	priv, err := seed.DerivePrivateKeyAtAccount(chain, account, o.index)
	if err != nil {
		return nil, err
	}
	got, err := wallet.DeriveAddressFromKey(priv, chain)
	if err != nil {
		return nil, err
	}
	if got != address {
		return nil, fmt.Errorf("treasury: derived key for %s %s gives %s", chain, address, got)
	}
	return priv, nil
}

// sweepDestination is where funds at one of our derived addresses are swept
// to: the tenant-supplied parent's main address, or the platform's.
func (s *Store) sweepDestination(ctx context.Context, chain wallet.Chain, address string) (string, error) {
	o, err := s.originOf(ctx, chain, address)
	if err != nil {
		return "", err
	}
	if o.parentID != nil {
		seed, err := s.parentSeed(ctx, *o.parentID)
		if err != nil {
			return "", err
		}
		return wallet.DeriveAddressAtAccount(seed, chain, tenantParentAccount, 0)
	}
	if s.seed == nil {
		return "", ErrHDWalletNotInitialized
	}
	return wallet.DeriveAddressAtAccount(s.seed, chain, platformMainAccount, 0)
}
