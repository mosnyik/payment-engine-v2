package treasury

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// Collection modes. Ops switch an asset to merchant per tenant
// (treasury_tenant_collection_modes); an asset left unset uses the
// corridor's own collection bindings, whose address decides between
// platform and tenant (see ReserveAddress). Frozen on the session.
const (
	// CollectionModePlatform: the crypto is ours (a platform-seed HD
	// address, or a partner custodian); we pay the fiat out.
	CollectionModePlatform = "platform"
	// CollectionModeMerchant: the tenant's own wallet, switched on by ops;
	// the merchant is told on WhatsApp what to pay.
	CollectionModeMerchant = "merchant"
	// CollectionModeTenant: the crypto goes to the tenant — the wallet they
	// registered, or an HD address of the parent mnemonic they gave us
	// (swept to their parent wallet). The tenant pays the recipient and our
	// spread, and reports the payout (POST /v2/sessions/{id}/payout).
	CollectionModeTenant = "tenant"
)

var (
	// ErrMerchantWalletNotConfigured: the asset is in merchant mode but the
	// tenant has no usable wallet for the network. Never falls back to one
	// of our addresses — the merchant expects the funds in their own wallet.
	ErrMerchantWalletNotConfigured = errors.New("treasury: merchant wallet not configured")
	// ErrAddressInUse: the merchant wallet already has an open reservation
	// (idx_treasury_reservations_open_address allows one per address).
	ErrAddressInUse = errors.New("treasury: address already has an open reservation")
)

// merchantAssetChains lists the chains an asset can be received on in
// merchant mode (same mapping as v1's ASSET_WALLET_CHAINS, with BSC as its
// own chain since v2 registers wallets per chain).
var merchantAssetChains = map[string][]wallet.Chain{
	"BTC":  {wallet.Bitcoin},
	"ETH":  {wallet.Ethereum},
	"BNB":  {wallet.BSC},
	"TRX":  {wallet.Tron},
	"USDT": {wallet.Tron, wallet.Ethereum, wallet.BSC},
	"USDC": {wallet.Ethereum, wallet.BSC},
}

// MerchantCollectionAssets is every asset merchant mode can be set for.
func MerchantCollectionAssets() []string {
	out := make([]string, 0, len(merchantAssetChains))
	for a := range merchantAssetChains {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

var merchantWalletChains = []wallet.Chain{wallet.Bitcoin, wallet.Ethereum, wallet.BSC, wallet.Tron}

// whatsappPhonePattern is E.164 after spaces, dashes and brackets are
// stripped: "+" then 8-15 digits, no leading zero.
var whatsappPhonePattern = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)

// NormalizeWhatsAppPhone strips spaces, dashes, dots and brackets.
func NormalizeWhatsAppPhone(phone string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case ' ', '-', '.', '(', ')', '\t':
			return -1
		}
		return r
	}, strings.TrimSpace(phone))
}

// MerchantCollection is a tenant's merchant-collection settings.
type MerchantCollection struct {
	// Modes holds only assets set to merchant mode, e.g. {"BTC": "merchant"}.
	Modes         map[string]string
	WhatsAppPhone string
	// Wallets are the tenant's registered wallets by chain.
	Wallets map[wallet.Chain]string
}

// MerchantCollectionUpdate changes some of the settings. A nil field is
// left as it is. In Modes, "platform" turns merchant mode off for that
// asset; in Wallets, "" removes the wallet for that chain.
type MerchantCollectionUpdate struct {
	Modes         map[string]string
	WhatsAppPhone *string
	Wallets       map[wallet.Chain]string
}

// MerchantConfigError lists every problem with the settings as they would
// be after an update. Nothing is saved when it is returned.
type MerchantConfigError struct {
	Problems []string
}

func (e *MerchantConfigError) Error() string {
	return "treasury: invalid merchant collection settings: " + strings.Join(e.Problems, "; ")
}

// GetMerchantCollection loads a tenant's merchant-collection settings.
func (s *Store) GetMerchantCollection(ctx context.Context, tenantID uuid.UUID) (*MerchantCollection, error) {
	return s.loadMerchantCollection(ctx, s.pool, tenantID)
}

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (s *Store) loadMerchantCollection(ctx context.Context, q queryer, tenantID uuid.UUID) (*MerchantCollection, error) {
	mc := &MerchantCollection{Modes: map[string]string{}, Wallets: map[wallet.Chain]string{}}
	if err := q.QueryRow(ctx, `SELECT whatsapp_phone FROM tenants WHERE id = $1`, tenantID).Scan(&mc.WhatsAppPhone); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("treasury: tenant %s not found", tenantID)
		}
		return nil, fmt.Errorf("treasury: load whatsapp phone: %w", err)
	}

	rows, err := q.Query(ctx, `SELECT crypto_asset, mode FROM treasury_tenant_collection_modes WHERE tenant_id = $1 AND mode = $2`, tenantID, CollectionModeMerchant)
	if err != nil {
		return nil, fmt.Errorf("treasury: load collection modes: %w", err)
	}
	for rows.Next() {
		var asset, mode string
		if err := rows.Scan(&asset, &mode); err != nil {
			rows.Close()
			return nil, fmt.Errorf("treasury: scan collection mode: %w", err)
		}
		mc.Modes[asset] = mode
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("treasury: load collection modes: %w", err)
	}

	rows, err = q.Query(ctx, `SELECT chain, address FROM treasury_tenant_custom_wallets WHERE tenant_id = $1`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("treasury: load tenant wallets: %w", err)
	}
	for rows.Next() {
		var chain, address string
		if err := rows.Scan(&chain, &address); err != nil {
			rows.Close()
			return nil, fmt.Errorf("treasury: scan tenant wallet: %w", err)
		}
		mc.Wallets[wallet.Chain(chain)] = address
	}
	rows.Close()
	return mc, rows.Err()
}

// validateMerchantWallet is wallet.ValidateAddress plus the EVM zero
// address, which nobody can spend from.
func validateMerchantWallet(chain wallet.Chain, address string) error {
	if err := wallet.ValidateAddress(chain, address); err != nil {
		return err
	}
	if (chain == wallet.Ethereum || chain == wallet.BSC) && strings.Trim(strings.TrimPrefix(strings.ToLower(address), "0x"), "0") == "" {
		return errors.New("the zero address can't receive payments")
	}
	return nil
}

// ValidateMerchantCollection returns every problem with mc; empty means
// valid. Each wallet set must be a valid mainnet address for its chain,
// every merchant-mode asset needs a valid wallet on a chain it can be
// received on, and any merchant-mode asset needs a WhatsApp number (the
// settlement instruction goes there).
func ValidateMerchantCollection(mc *MerchantCollection) []string {
	var problems []string
	for _, chain := range merchantWalletChains {
		if address := mc.Wallets[chain]; address != "" {
			if err := validateMerchantWallet(chain, address); err != nil {
				problems = append(problems, fmt.Sprintf("wallets.%s: not a valid %s address", chain, chain))
			}
		}
	}
	for chain := range mc.Wallets {
		if !isMerchantWalletChain(chain) {
			problems = append(problems, fmt.Sprintf("wallets.%s: unsupported chain", chain))
		}
	}

	var merchantAssets []string
	for asset, mode := range mc.Modes {
		chains, known := merchantAssetChains[asset]
		switch {
		case !known:
			problems = append(problems, fmt.Sprintf("collection_modes.%s: unsupported asset", asset))
			continue
		case mode != CollectionModeMerchant && mode != CollectionModePlatform:
			problems = append(problems, fmt.Sprintf("collection_modes.%s: must be %q or %q", asset, CollectionModeMerchant, CollectionModePlatform))
			continue
		case mode != CollectionModeMerchant:
			continue
		}
		merchantAssets = append(merchantAssets, asset)
		hasWallet := false
		names := make([]string, len(chains))
		for i, chain := range chains {
			names[i] = "wallets." + string(chain)
			if a := mc.Wallets[chain]; a != "" && validateMerchantWallet(chain, a) == nil {
				hasWallet = true
			}
		}
		if !hasWallet {
			problems = append(problems, fmt.Sprintf("collection_modes.%s: merchant mode needs a valid %s", asset, strings.Join(names, " or ")))
		}
	}

	if len(merchantAssets) > 0 {
		switch {
		case mc.WhatsAppPhone == "":
			problems = append(problems, "whatsapp_phone: required when any asset uses merchant collection")
		case !whatsappPhonePattern.MatchString(mc.WhatsAppPhone):
			problems = append(problems, "whatsapp_phone: must include the country code, e.g. +2348012345678")
		}
	} else if mc.WhatsAppPhone != "" && !whatsappPhonePattern.MatchString(mc.WhatsAppPhone) {
		problems = append(problems, "whatsapp_phone: must include the country code, e.g. +2348012345678")
	}
	sort.Strings(problems)
	return problems
}

func isMerchantWalletChain(chain wallet.Chain) bool {
	for _, c := range merchantWalletChains {
		if c == chain {
			return true
		}
	}
	return false
}

// UpdateMerchantCollection applies u to a tenant's settings, validating
// them as they will be afterwards. Nothing is saved if any check fails
// (*MerchantConfigError lists every problem). Sessions already open keep
// the mode and address they were issued with.
func (s *Store) UpdateMerchantCollection(ctx context.Context, tenantID uuid.UUID, u MerchantCollectionUpdate) (*MerchantCollection, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("treasury: begin merchant collection update: %w", err)
	}
	defer tx.Rollback(ctx) // no-op once committed

	// Serialize concurrent updates for one tenant.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM tenants WHERE id = $1 FOR UPDATE`, tenantID); err != nil {
		return nil, fmt.Errorf("treasury: lock tenant: %w", err)
	}
	mc, err := s.loadMerchantCollection(ctx, tx, tenantID)
	if err != nil {
		return nil, err
	}

	for asset, mode := range u.Modes {
		asset = strings.ToUpper(strings.TrimSpace(asset))
		mode = strings.ToLower(strings.TrimSpace(mode))
		if mode == CollectionModePlatform {
			if _, known := merchantAssetChains[asset]; known {
				delete(mc.Modes, asset)
				continue
			}
		}
		mc.Modes[asset] = mode
	}
	if u.WhatsAppPhone != nil {
		mc.WhatsAppPhone = NormalizeWhatsAppPhone(*u.WhatsAppPhone)
	}
	for chain, address := range u.Wallets {
		chain = wallet.Chain(strings.ToLower(strings.TrimSpace(string(chain))))
		address = strings.TrimSpace(address)
		if address == "" {
			delete(mc.Wallets, chain)
			continue
		}
		mc.Wallets[chain] = address
	}

	if problems := ValidateMerchantCollection(mc); len(problems) > 0 {
		return nil, &MerchantConfigError{Problems: problems}
	}

	if _, err := tx.Exec(ctx, `UPDATE tenants SET whatsapp_phone = $2 WHERE id = $1`, tenantID, mc.WhatsAppPhone); err != nil {
		return nil, fmt.Errorf("treasury: save whatsapp phone: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM treasury_tenant_collection_modes WHERE tenant_id = $1`, tenantID); err != nil {
		return nil, fmt.Errorf("treasury: clear collection modes: %w", err)
	}
	for asset, mode := range mc.Modes {
		if _, err := tx.Exec(ctx,
			`INSERT INTO treasury_tenant_collection_modes (tenant_id, crypto_asset, mode) VALUES ($1, $2, $3)`,
			tenantID, asset, mode,
		); err != nil {
			return nil, fmt.Errorf("treasury: save collection mode: %w", err)
		}
	}
	for chain, address := range u.Wallets {
		chain = wallet.Chain(strings.ToLower(strings.TrimSpace(string(chain))))
		if strings.TrimSpace(address) == "" {
			if _, err := tx.Exec(ctx, `DELETE FROM treasury_tenant_custom_wallets WHERE tenant_id = $1 AND chain = $2`, tenantID, string(chain)); err != nil {
				return nil, fmt.Errorf("treasury: remove tenant wallet: %w", err)
			}
			continue
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO treasury_tenant_custom_wallets (tenant_id, chain, address, address_tag)
			 VALUES ($1, $2, $3, '')
			 ON CONFLICT (tenant_id, chain) DO UPDATE SET address = EXCLUDED.address, registered_at = now()`,
			tenantID, string(chain), mc.Wallets[chain],
		); err != nil {
			return nil, fmt.Errorf("treasury: save tenant wallet: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("treasury: commit merchant collection update: %w", err)
	}
	return mc, nil
}

// merchantCollectionMode reports whether tenantID collects cryptoAsset into
// its own wallet.
func (s *Store) merchantCollectionMode(ctx context.Context, tenantID uuid.UUID, cryptoAsset string) (bool, error) {
	var mode string
	err := s.pool.QueryRow(ctx,
		`SELECT mode FROM treasury_tenant_collection_modes WHERE tenant_id = $1 AND crypto_asset = $2`,
		tenantID, cryptoAsset,
	).Scan(&mode)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("treasury: load collection mode: %w", err)
	}
	return mode == CollectionModeMerchant, nil
}

// merchantWalletFor returns the tenant's wallet for a merchant-mode asset on
// network, re-validated at use time (catches anything stored before
// validation existed).
func (s *Store) merchantWalletFor(ctx context.Context, tenantID uuid.UUID, cryptoAsset, cryptoNetwork string) (ProviderAddress, error) {
	chain, ok := wallet.ChainForNetwork(cryptoNetwork)
	if !ok {
		return ProviderAddress{}, fmt.Errorf("%w: %s is not a supported network", ErrMerchantWalletNotConfigured, cryptoNetwork)
	}
	receivable := false
	for _, c := range merchantAssetChains[cryptoAsset] {
		if c == chain {
			receivable = true
		}
	}
	if !receivable {
		return ProviderAddress{}, fmt.Errorf("%w: %s can't be received on %s", ErrMerchantWalletNotConfigured, cryptoAsset, cryptoNetwork)
	}
	address, tag, err := s.getTenantCustomWallet(ctx, tenantID, chain)
	if errors.Is(err, ErrTenantWalletNotRegistered) {
		return ProviderAddress{}, fmt.Errorf("%w: no %s wallet set for this tenant", ErrMerchantWalletNotConfigured, chain)
	}
	if err != nil {
		return ProviderAddress{}, err
	}
	if err := validateMerchantWallet(chain, address); err != nil {
		return ProviderAddress{}, fmt.Errorf("%w: stored %s wallet is not a valid address", ErrMerchantWalletNotConfigured, chain)
	}
	return ProviderAddress{Address: address, AddressTag: tag}, nil
}

// MerchantDepositAddress reports whether tenantID collects cryptoAsset into
// its own wallet and, if so, the wallet a deposit on cryptoNetwork would go
// to. ErrMerchantWalletNotConfigured when merchant mode is on but there is
// no usable wallet — checked before a session is created, so a merchant
// session never exists without somewhere to be paid.
func (s *Store) MerchantDepositAddress(ctx context.Context, tenantID uuid.UUID, cryptoAsset, cryptoNetwork string) (address string, merchant bool, err error) {
	merchant, err = s.merchantCollectionMode(ctx, tenantID, cryptoAsset)
	if err != nil || !merchant {
		return "", false, err
	}
	addr, err := s.merchantWalletFor(ctx, tenantID, cryptoAsset, cryptoNetwork)
	if err != nil {
		return "", true, err
	}
	return addr.Address, true, nil
}

// ConfirmedDepositTxRefs lists the transactions confirmed against a
// reservation, oldest first — the evidence a merchant settlement
// instruction carries.
func (s *Store) ConfirmedDepositTxRefs(ctx context.Context, reservationID uuid.UUID) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT tx_reference FROM treasury_deposits
		 WHERE reservation_id = $1 AND status = 'confirmed'
		 ORDER BY confirmed_at NULLS LAST, detected_at`,
		reservationID,
	)
	if err != nil {
		return nil, fmt.Errorf("treasury: confirmed deposit txs: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return nil, fmt.Errorf("treasury: confirmed deposit txs: scan: %w", err)
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}
