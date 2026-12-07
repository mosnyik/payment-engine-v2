// Package treasury is the crypto-collection layer: provider adapters
// reserve a deposit address per corridor, a webhook-driven pipeline tracks
// deposit state (pending → detected → confirmed), and custody balances
// record what a partner-custodied provider reports holding on our behalf.
//
// Phase 4 step 1 only: the Busha partner-custodied adapter (see
// ARCHITECTURE.md §2/§3). Self-custody HD wallets — key derivation, chain
// watchers, sweep policy — are a separate future step and not built here;
// no sweep-execution table or self-custody adapter exists yet.
package treasury

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/platform/eventbus"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

var (
	ErrNoProviderAvailable = errors.New("treasury: no active, enabled collection provider available for this corridor")
	ErrReservationNotFound = errors.New("treasury: reservation not found")
)

// AddressReservation is a persisted record of one deposit address handed
// out for a corridor.
type AddressReservation struct {
	Amount            string
	ExpiresAt         *time.Time
	ID                uuid.UUID
	TenantID          uuid.UUID
	CorridorID        uuid.UUID
	ProviderName      string
	CustodyType       CustodyType
	CryptoAsset       string
	CryptoNetwork     string
	Address           string
	AddressTag        string
	ProviderReference string
	Status            string
	ReservedAt        time.Time
	ReleasedAt        *time.Time
	// ExpectedAmount is the crypto amount the session asked the depositor
	// to send — what the watcher ranks candidate transactions against.
	// nil when the reservation was made without a quote.
	ExpectedAmount *decimal.Decimal
	// CollectionMode is who ends up with the crypto — platform, merchant
	// or tenant (set by ReserveAddress; not stored on the reservation —
	// sessions keep it).
	CollectionMode string
}

// DepositInstructions is the caller-facing shape returned by
// GetDepositInstructions — what Phase 5's session module hands to a
// depositor.
type DepositInstructions struct {
	ReservationID uuid.UUID  `json:"reservation_id"`
	TenantID      uuid.UUID  `json:"-"`
	ProviderName  string     `json:"provider"`
	CryptoAsset   string     `json:"crypto_asset"`
	CryptoNetwork string     `json:"crypto_network"`
	Address       string     `json:"address"`
	AddressTag    string     `json:"address_tag,omitempty"`
	Amount        string     `json:"amount"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	// CollectionMode: CollectionModeMerchant or CollectionModeTenant when
	// the crypto goes to the tenant (we never pay the fiat), else
	// CollectionModePlatform. Not part of the stored instructions.
	CollectionMode string `json:"-"`
}

// Deposit is the webhook-driven state of one deposit against a
// reservation.
type Deposit struct {
	ID              uuid.UUID
	ReservationID   uuid.UUID
	Status          string
	CryptoAsset     string
	Amount          decimal.Decimal
	TxReference     string
	ProviderPayload []byte
	DetectedAt      *time.Time
	ConfirmedAt     *time.Time
}

// CustodyBalance is the latest snapshot a partner-custodied provider
// reports holding on our behalf for one asset.
type CustodyBalance struct {
	ProviderName string
	CryptoAsset  string
	Balance      decimal.Decimal
	AsOf         time.Time
}

// Config is what main.go builds from *config.Config to construct a Store —
// same convention rate.Config/corridor follow, taking already-extracted
// values rather than importing platform/config directly.
type Config struct {
	Busha CollectionProviderConfig

	Bitcoin  ChainConfig
	Ethereum ChainConfig
	BSC      ChainConfig
	Tron     ChainConfig

	Watcher WatcherConfig
	Sweep   SweepConfig

	// TenantWebhookTimeout/TenantWebhookMaxRetries tune the minimal
	// tenant-notification sender (see tenant_notify.go). Zero values fall
	// back to sensible defaults in New.
	TenantWebhookTimeout    time.Duration
	TenantWebhookMaxRetries int

	// SandboxMode registers the fake sandbox collection provider (see
	// sandbox_provider.go) — set from config.Config.SandboxMode by
	// cmd/server/stores.go.
	SandboxMode bool
}

// ChainConfig mirrors config.ChainConfig. APIURL/APIKey are the explorer
// the watcher reads (watcher.go); RPCURL is the EVM JSON-RPC node sweeps
// use (evm_rpc.go).
type ChainConfig struct {
	Enabled          bool
	APIURL           string
	APIKey           string
	RPCURL           string
	MinConfirmations int
}

// WatcherConfig mirrors config.WatcherConfig — see watcher.go.
type WatcherConfig struct {
	PollInterval time.Duration
	// MaxWatchAge stops polling an address this long after it was issued
	// if no payment has been seen at it. Zero means no limit.
	MaxWatchAge time.Duration
}

// SweepConfig mirrors config.SweepConfig — see sweep.go.
type SweepConfig struct {
	StableBalanceThreshold decimal.Decimal
	StableTimeBackstop     time.Duration
	// MaxAttempts caps how often a failed sweep is retried before ops are
	// paged (default 5); RetryDelay is the wait after a failure (default 10m).
	MaxAttempts int
	RetryDelay  time.Duration
}

type Store struct {
	pool               *db.Pool
	corridorStore      *corridor.Store
	providers          map[string]CollectionProvider
	bushaWebhookSecret string

	// seed is the decrypted HD wallet seed, populated by LoadHDWalletSeed.
	// nil until then — the self-custody provider stays disabled (see
	// selfCustodyProvider.IsEnabled) until a seed has been loaded.
	seed *wallet.Seed
	// hd holds the key that decrypts tenant parent mnemonics and the
	// decrypted parents themselves (see hd_parent.go).
	hd hdState

	// tenantWebhooks resolves a tenant's webhook URL/signing secret for
	// tenant-custom-wallet deposit notifications (see tenant_notify.go).
	// nil-safe — unset means notifications are skipped, not a crash; set
	// via SetTenantWebhookLookup.
	tenantWebhooks          TenantWebhookLookup
	tenantWebhookClient     *http.Client
	tenantWebhookMaxRetries int

	// bus publishes treasury.deposit_detected/treasury.deposit_confirmed
	// (see recordDepositTransition in webhook.go) for Phase 5's session
	// module to subscribe to. Optional, nil-safe — a Store with none set
	// just skips publishing, same convention as tenantWebhooks above; every
	// existing test constructs a Store without one and is unaffected.
	bus *eventbus.Bus
}

// SetEventBus wires this Store to publish deposit-state-transition events.
// Optional — nil-safe, see the bus field's doc comment.
func (s *Store) SetEventBus(bus *eventbus.Bus) {
	s.bus = bus
}

// RegisterCollectionProvider adds (or replaces) a collection adapter under
// its Name, for corridors to bind. Call before the Store is in use — the
// map isn't guarded. The built-in adapters are registered by New.
func (s *Store) RegisterCollectionProvider(p CollectionProvider) {
	s.providers[p.Name()] = p
}

// HasProvider reports whether name is a registered collection adapter
// (enabled or not) — the admin corridor-create endpoint's binding check.
func (s *Store) HasProvider(name string) bool {
	_, ok := s.providers[name]
	return ok
}

// ProviderNames lists every registered collection adapter by name, with
// whether it is enabled (configured) — the admin corridor form's choices.
func (s *Store) ProviderNames() map[string]bool {
	out := make(map[string]bool, len(s.providers))
	for name, p := range s.providers {
		out[name] = p.IsEnabled()
	}
	return out
}

func New(pool *db.Pool, corridorStore *corridor.Store, cfg Config) *Store {
	busha := newBushaProvider(cfg.Busha)
	maxRetries := cfg.TenantWebhookMaxRetries
	if maxRetries <= 0 {
		maxRetries = 3
	}
	s := &Store{
		pool:                    pool,
		corridorStore:           corridorStore,
		bushaWebhookSecret:      cfg.Busha.WebhookSecret,
		tenantWebhookMaxRetries: maxRetries,
	}
	if cfg.TenantWebhookTimeout > 0 {
		s.tenantWebhookClient = &http.Client{Timeout: cfg.TenantWebhookTimeout}
	}
	selfCustody := &selfCustodyProvider{store: s}
	tenantWallet := &tenantProvidedWalletProvider{store: s}
	s.providers = map[string]CollectionProvider{
		busha.Name():        busha,
		selfCustody.Name():  selfCustody,
		tenantWallet.Name(): tenantWallet,
	}
	if cfg.SandboxMode {
		sandbox := sandboxCollectionProvider{}
		s.providers[sandbox.Name()] = sandbox
	}
	return s
}

// ReserveAddress picks the corridor's active collection-provider bindings
// (corridor.ListActiveProviders, priority order) and reserves an address
// from the first one with a registered, enabled adapter — failing over to
// the next binding on error, same failover shape corridor's provider
// bindings already establish for other provider types. tenantID is whose
// deposit this reservation is for — see CollectionProvider's doc comment.
func (s *Store) ReserveAddress(ctx context.Context, tenantID, corridorID uuid.UUID, requests ...DepositRequest) (*AddressReservation, error) {
	corr, err := s.corridorStore.GetCorridorByID(ctx, corridorID)
	if err != nil {
		return nil, fmt.Errorf("treasury: reserve address: %w", err)
	}

	var expected *decimal.Decimal
	if len(requests) > 0 && requests[0].Amount.IsPositive() {
		amount := requests[0].Amount
		expected = &amount
	}

	// Merchant collection: the tenant's own wallet, whatever the corridor's
	// bindings say, and never a fallback to one of our addresses.
	merchant, err := s.merchantCollectionMode(ctx, tenantID, corr.CryptoAsset)
	if err != nil {
		return nil, fmt.Errorf("treasury: reserve address: %w", err)
	}
	if merchant {
		addr, err := s.merchantWalletFor(ctx, tenantID, corr.CryptoAsset, corr.CryptoNetwork)
		if err != nil {
			return nil, err
		}
		r, err := s.persistReservation(ctx, tenantID, corridorID, s.providers["tenant_provided_wallet"], corr.CryptoAsset, corr.CryptoNetwork, addr, expected)
		if isUniqueViolation(err) {
			return nil, ErrAddressInUse
		}
		if err != nil {
			return nil, err
		}
		r.CollectionMode = CollectionModeMerchant
		return r, nil
	}

	bindings, err := s.corridorStore.ListActiveProviders(ctx, corridorID, corridor.ProviderTypeCollection)
	if err != nil {
		return nil, fmt.Errorf("treasury: reserve address: %w", err)
	}

	var lastErr error
	for _, b := range bindings {
		provider, ok := s.providers[b.ProviderName]
		if !ok || !provider.IsEnabled() {
			continue
		}
		// An HD address picked as free can be reserved by a concurrent
		// request first (one open reservation per address); pick again —
		// the next pass skips it — rather than fail this one.
		for attempt := 1; ; attempt++ {
			var addr ProviderAddress
			if quoted, ok := provider.(quotedCollectionProvider); ok && len(requests) > 0 {
				addr, err = quoted.ReserveDeposit(ctx, tenantID, corr.CryptoAsset, corr.CryptoNetwork, requests[0])
			} else {
				addr, err = provider.ReserveAddress(ctx, tenantID, corr.CryptoAsset, corr.CryptoNetwork)
			}
			if err != nil {
				lastErr = err
				break
			}
			r, err := s.persistReservation(ctx, tenantID, corridorID, provider, corr.CryptoAsset, corr.CryptoNetwork, addr, expected)
			if isUniqueViolation(err) && provider.CustodyType() == CustodyTypeSelf && attempt < maxHDReserveAttempts {
				continue
			}
			if isUniqueViolation(err) && provider.CustodyType() == CustodyTypeTenantProvided {
				// The tenant's wallet is waiting on another session's
				// payment (one open reservation per address).
				return nil, ErrAddressInUse
			}
			if err != nil {
				return nil, err
			}
			if r.CollectionMode, err = s.bindingCollectionMode(ctx, r); err != nil {
				return nil, err
			}
			return r, nil
		}
	}
	if lastErr != nil {
		return nil, fmt.Errorf("%w: last error: %v", ErrNoProviderAvailable, lastErr)
	}
	return nil, ErrNoProviderAvailable
}

func (s *Store) persistReservation(ctx context.Context, tenantID, corridorID uuid.UUID, provider CollectionProvider, cryptoAsset, cryptoNetwork string, addr ProviderAddress, expectedAmount *decimal.Decimal) (*AddressReservation, error) {
	r := &AddressReservation{
		Amount:            addr.Amount,
		ExpiresAt:         addr.ExpiresAt,
		TenantID:          tenantID,
		CorridorID:        corridorID,
		ProviderName:      provider.Name(),
		CustodyType:       provider.CustodyType(),
		CryptoAsset:       cryptoAsset,
		CryptoNetwork:     cryptoNetwork,
		Address:           addr.Address,
		AddressTag:        addr.AddressTag,
		ProviderReference: addr.ProviderReference,
		Status:            "reserved",
		ReservedAt:        time.Now(),
		ExpectedAmount:    expectedAmount,
	}
	err := s.pool.QueryRow(ctx,
		`INSERT INTO treasury_address_reservations
		   (tenant_id, corridor_id, provider_name, custody_type, crypto_asset, crypto_network,
		    address, address_tag, provider_reference, status, reserved_at, expected_amount)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		 RETURNING id`,
		r.TenantID, r.CorridorID, r.ProviderName, string(r.CustodyType), r.CryptoAsset, r.CryptoNetwork,
		r.Address, r.AddressTag, r.ProviderReference, r.Status, r.ReservedAt, r.ExpectedAmount,
	).Scan(&r.ID)
	if err != nil {
		return nil, fmt.Errorf("treasury: persist reservation: %w", err)
	}
	return r, nil
}

// GetReservation looks up a previously persisted reservation by id.
func (s *Store) GetReservation(ctx context.Context, id uuid.UUID) (*AddressReservation, error) {
	var r AddressReservation
	var custodyType string
	r.ID = id
	err := s.pool.QueryRow(ctx,
		`SELECT tenant_id, corridor_id, provider_name, custody_type, crypto_asset, crypto_network,
		        address, address_tag, provider_reference, status, reserved_at, released_at, expected_amount
		 FROM treasury_address_reservations WHERE id = $1`,
		id,
	).Scan(&r.TenantID, &r.CorridorID, &r.ProviderName, &custodyType, &r.CryptoAsset, &r.CryptoNetwork,
		&r.Address, &r.AddressTag, &r.ProviderReference, &r.Status, &r.ReservedAt, &r.ReleasedAt, &r.ExpectedAmount)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrReservationNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("treasury: get reservation: %w", err)
	}
	r.CustodyType = CustodyType(custodyType)
	return &r, nil
}

// GetDepositInstructions is the method Phase 5's session module actually
// calls: reserves an address and formats it into the caller-facing DTO a
// depositor is shown.
func (s *Store) GetDepositInstructions(ctx context.Context, tenantID, corridorID uuid.UUID, requests ...DepositRequest) (*DepositInstructions, error) {
	r, err := s.ReserveAddress(ctx, tenantID, corridorID, requests...)
	if err != nil {
		return nil, err
	}
	return &DepositInstructions{
		Amount:         r.Amount,
		ExpiresAt:      r.ExpiresAt,
		ReservationID:  r.ID,
		TenantID:       r.TenantID,
		ProviderName:   r.ProviderName,
		CryptoAsset:    r.CryptoAsset,
		CryptoNetwork:  r.CryptoNetwork,
		Address:        r.Address,
		AddressTag:     r.AddressTag,
		CollectionMode: collectionModeFor(r),
	}, nil
}

// collectionModeFor is the reservation's mode, platform when unset.
func collectionModeFor(r *AddressReservation) string {
	if r.CollectionMode == "" {
		return CollectionModePlatform
	}
	return r.CollectionMode
}

// bindingCollectionMode decides who ends up with the crypto paid to an
// address a corridor binding issued: the tenant for their own registered
// wallet, and for an HD address derived from the parent mnemonic they gave
// us (it's swept to their parent wallet); otherwise us.
func (s *Store) bindingCollectionMode(ctx context.Context, r *AddressReservation) (string, error) {
	switch r.CustodyType {
	case CustodyTypeTenantProvided:
		return CollectionModeTenant, nil
	case CustodyTypeSelf:
		chain, _ := wallet.ChainForNetwork(r.CryptoNetwork)
		var tenantParent bool
		err := s.pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM derived_addresses WHERE chain = $1 AND address = $2 AND parent_id IS NOT NULL)`,
			string(chain), r.Address,
		).Scan(&tenantParent)
		if err != nil {
			return "", fmt.Errorf("treasury: check address parent: %w", err)
		}
		if tenantParent {
			return CollectionModeTenant, nil
		}
	}
	return CollectionModePlatform, nil
}

// RecordCustodyBalance upserts the latest balance a partner-custodied
// provider reports holding for one asset. Populated ad hoc or via webhook
// for now — no background poller exists yet, since Busha's real
// balance-check endpoint isn't known (see providers.go TODOs); a periodic
// reconciliation job is Phase 8 territory once a real spec exists.
func (s *Store) RecordCustodyBalance(ctx context.Context, providerName, cryptoAsset string, balance decimal.Decimal, asOf time.Time) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO treasury_custody_balances (provider_name, crypto_asset, balance, as_of)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (provider_name, crypto_asset) DO UPDATE SET
		   balance = EXCLUDED.balance,
		   as_of = EXCLUDED.as_of,
		   updated_at = now()`,
		providerName, cryptoAsset, balance, asOf,
	)
	if err != nil {
		return fmt.Errorf("treasury: record custody balance: %w", err)
	}
	return nil
}

// GetConfirmedDepositTotal sums every confirmed deposit against a
// reservation, regardless of sweep state — unlike getSweepableDeposits
// (sweep.go), which excludes already-swept deposits. Settlement fires
// independently of sweep timing (ARCHITECTURE.md §8 rule 2: "sweep is not a
// session status") and must see the full confirmed amount even if the
// watcher already swept it inline.
func (s *Store) GetConfirmedDepositTotal(ctx context.Context, reservationID uuid.UUID) (decimal.Decimal, error) {
	var total decimal.Decimal
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(SUM(amount), 0) FROM treasury_deposits
		 WHERE reservation_id = $1 AND status = 'confirmed'`,
		reservationID,
	).Scan(&total)
	if err != nil {
		return decimal.Decimal{}, fmt.Errorf("treasury: get confirmed deposit total: %w", err)
	}
	return total, nil
}

// ReleaseReservation marks a reservation released (CAS 'reserved'->'released'),
// freeing the address for reuse — ARCHITECTURE.md §8 rule 5: only at a
// terminal state (settled, or settlement_failed with retries exhausted, for
// settlement's callers). A reservation not currently 'reserved' (already
// released, or never existed) is not an error — same redelivery-safe
// convention every CAS transition in this codebase follows.
func (s *Store) ReleaseReservation(ctx context.Context, reservationID uuid.UUID) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE treasury_address_reservations SET status = 'released', released_at = now()
		 WHERE id = $1 AND status = 'reserved'`,
		reservationID,
	)
	if err != nil {
		return fmt.Errorf("treasury: release reservation: %w", err)
	}
	return nil
}

// GetCustodyBalance returns the latest recorded balance for a
// provider/asset pair.
func (s *Store) GetCustodyBalance(ctx context.Context, providerName, cryptoAsset string) (*CustodyBalance, error) {
	b := &CustodyBalance{ProviderName: providerName, CryptoAsset: cryptoAsset}
	err := s.pool.QueryRow(ctx,
		`SELECT balance, as_of FROM treasury_custody_balances WHERE provider_name = $1 AND crypto_asset = $2`,
		providerName, cryptoAsset,
	).Scan(&b.Balance, &b.AsOf)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("treasury: no custody balance recorded for %s/%s", providerName, cryptoAsset)
	}
	if err != nil {
		return nil, fmt.Errorf("treasury: get custody balance: %w", err)
	}
	return b, nil
}
