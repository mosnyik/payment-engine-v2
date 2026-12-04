package treasury

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

const (
	testBTCWallet  = "bc1qar0srrr7xfkvy5l643lydnw9re59gtzzwf5mdq"
	testTronWallet = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
)

func randomEVMAddress(t *testing.T) string {
	t.Helper()
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("random address: %v", err)
	}
	return "0x" + hex.EncodeToString(b)
}

func TestValidateMerchantCollection(t *testing.T) {
	phone := "+2348012345678"
	evm := "0x67c6b441b309ff5716f1929d94d0da507b16eab8"
	cases := []struct {
		name string
		mc   MerchantCollection
		want []string // substrings, one per expected problem
	}{
		{"valid BTC merchant", MerchantCollection{
			Modes: map[string]string{"BTC": "merchant"}, WhatsAppPhone: phone,
			Wallets: map[wallet.Chain]string{wallet.Bitcoin: testBTCWallet},
		}, nil},
		{"USDT can use a Tron wallet", MerchantCollection{
			Modes: map[string]string{"USDT": "merchant"}, WhatsAppPhone: phone,
			Wallets: map[wallet.Chain]string{wallet.Tron: testTronWallet},
		}, nil},
		{"no wallet for the asset", MerchantCollection{
			Modes: map[string]string{"BTC": "merchant"}, WhatsAppPhone: phone,
			Wallets: map[wallet.Chain]string{wallet.Ethereum: evm},
		}, []string{"collection_modes.BTC: merchant mode needs a valid wallets.bitcoin"}},
		{"invalid wallet, missing phone", MerchantCollection{
			Modes:   map[string]string{"BTC": "merchant"},
			Wallets: map[wallet.Chain]string{wallet.Bitcoin: "bc1-not-real"},
		}, []string{"collection_modes.BTC", "wallets.bitcoin: not a valid", "whatsapp_phone: required"}},
		{"phone without country code", MerchantCollection{
			Modes: map[string]string{"ETH": "merchant"}, WhatsAppPhone: "08012345678",
			Wallets: map[wallet.Chain]string{wallet.Ethereum: evm},
		}, []string{"whatsapp_phone: must include the country code"}},
		{"zero address", MerchantCollection{
			Modes: map[string]string{"ETH": "merchant"}, WhatsAppPhone: phone,
			Wallets: map[wallet.Chain]string{wallet.Ethereum: "0x0000000000000000000000000000000000000000"},
		}, []string{"collection_modes.ETH", "wallets.ethereum: not a valid"}},
		{"unsupported asset and mode", MerchantCollection{
			Modes: map[string]string{"DOGE": "merchant", "BTC": "sometimes"}, WhatsAppPhone: phone,
			Wallets: map[wallet.Chain]string{},
		}, []string{"collection_modes.BTC: must be", "collection_modes.DOGE: unsupported asset"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ValidateMerchantCollection(&tc.mc)
			if len(got) != len(tc.want) {
				t.Fatalf("expected %d problems %v, got %v", len(tc.want), tc.want, got)
			}
			for _, w := range tc.want {
				found := false
				for _, p := range got {
					if strings.Contains(p, w) {
						found = true
					}
				}
				if !found {
					t.Fatalf("expected a problem containing %q, got %v", w, got)
				}
			}
		})
	}
}

func TestUpdateMerchantCollection_AllOrNothing(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	tenantID := createTestTenant(t, pool)
	ctx := context.Background()

	// Invalid: merchant mode without a wallet or phone — nothing is saved,
	// not even the valid Tron wallet sent alongside.
	_, err := s.UpdateMerchantCollection(ctx, tenantID, MerchantCollectionUpdate{
		Modes:   map[string]string{"btc": "merchant"},
		Wallets: map[wallet.Chain]string{wallet.Tron: testTronWallet},
	})
	var invalid *MerchantConfigError
	if !errors.As(err, &invalid) || len(invalid.Problems) != 2 {
		t.Fatalf("expected two problems, got %v", err)
	}
	mc, err := s.GetMerchantCollection(ctx, tenantID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(mc.Modes) != 0 || len(mc.Wallets) != 0 || mc.WhatsAppPhone != "" {
		t.Fatalf("expected nothing saved, got %+v", mc)
	}

	phone := "+234 801-234-5678"
	mc, err = s.UpdateMerchantCollection(ctx, tenantID, MerchantCollectionUpdate{
		Modes:         map[string]string{"BTC": "merchant"},
		WhatsAppPhone: &phone,
		Wallets:       map[wallet.Chain]string{wallet.Bitcoin: testBTCWallet, wallet.Tron: testTronWallet},
	})
	if err != nil {
		t.Fatalf("valid update: %v", err)
	}
	want := &MerchantCollection{
		Modes:         map[string]string{"BTC": "merchant"},
		WhatsAppPhone: "+2348012345678",
		Wallets:       map[wallet.Chain]string{wallet.Bitcoin: testBTCWallet, wallet.Tron: testTronWallet},
	}
	if got, _ := s.GetMerchantCollection(ctx, tenantID); !reflect.DeepEqual(got, want) || !reflect.DeepEqual(mc, want) {
		t.Fatalf("expected %+v, got %+v (returned %+v)", want, got, mc)
	}

	// Removing the BTC wallet while BTC is in merchant mode is refused.
	if _, err := s.UpdateMerchantCollection(ctx, tenantID, MerchantCollectionUpdate{
		Wallets: map[wallet.Chain]string{wallet.Bitcoin: ""},
	}); !errors.As(err, &invalid) {
		t.Fatalf("expected removing the only BTC wallet to be refused, got %v", err)
	}

	// "platform" turns BTC off; then the wallet can go.
	if _, err := s.UpdateMerchantCollection(ctx, tenantID, MerchantCollectionUpdate{
		Modes:   map[string]string{"BTC": "platform"},
		Wallets: map[wallet.Chain]string{wallet.Bitcoin: ""},
	}); err != nil {
		t.Fatalf("turn off: %v", err)
	}
	got, _ := s.GetMerchantCollection(ctx, tenantID)
	if len(got.Modes) != 0 || got.Wallets[wallet.Bitcoin] != "" || got.Wallets[wallet.Tron] != testTronWallet {
		t.Fatalf("expected BTC off and its wallet removed, got %+v", got)
	}
}

// merchantCorridor is a USDT/ethereum corridor whose own collection binding
// is fallback — which merchant mode must bypass.
func merchantCorridor(t *testing.T, pool *db.Pool, fallback *fakeCollectionProvider) (*Store, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	cs := corridor.New(pool)
	corridorID, err := cs.UpsertCorridor(ctx, corridor.UpsertCorridorInput{
		CryptoAsset: "USDT", CryptoNetwork: "ethereum", FiatCurrency: "TST" + uuid.NewString()[:8],
		Active: true, TravelRuleWindow: time.Hour, ComplianceHoldTimeout: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("upsert corridor: %v", err)
	}
	if _, err := cs.UpsertProviderBinding(ctx, corridorID, corridor.ProviderTypeCollection, fallback.name, 1, true, nil); err != nil {
		t.Fatalf("bind: %v", err)
	}
	s := newTestStore(pool, cs, fallback)
	tenantWallet := &tenantProvidedWalletProvider{store: s}
	s.providers[tenantWallet.Name()] = tenantWallet
	return s, corridorID
}

func TestReserveAddress_MerchantModeUsesTenantWallet(t *testing.T) {
	pool := openTestPool(t)
	fallback := &fakeCollectionProvider{name: "fallback-" + uuid.NewString()[:8], enabled: true, custody: CustodyTypeSelf,
		address: ProviderAddress{Address: randomEVMAddress(t)}}
	s, corridorID := merchantCorridor(t, pool, fallback)
	tenantID := createTestTenant(t, pool)
	ctx := context.Background()

	// Without merchant mode the corridor's binding is used.
	r, err := s.GetDepositInstructions(ctx, tenantID, corridorID)
	if err != nil {
		t.Fatalf("platform reserve: %v", err)
	}
	releaseReservationOnCleanup(t, s, r.ReservationID)
	if r.Address != fallback.address.Address || r.CollectionMode != CollectionModePlatform {
		t.Fatalf("expected the corridor's address in platform mode, got %+v", r)
	}

	merchantWallet := randomEVMAddress(t)
	phone := "+2348012345678"
	if _, err := s.UpdateMerchantCollection(ctx, tenantID, MerchantCollectionUpdate{
		Modes: map[string]string{"USDT": "merchant"}, WhatsAppPhone: &phone,
		Wallets: map[wallet.Chain]string{wallet.Ethereum: merchantWallet},
	}); err != nil {
		t.Fatalf("enable merchant mode: %v", err)
	}
	r, err = s.GetDepositInstructions(ctx, tenantID, corridorID, DepositRequest{Amount: decimal.NewFromInt(10)})
	if err != nil {
		t.Fatalf("merchant reserve: %v", err)
	}
	releaseReservationOnCleanup(t, s, r.ReservationID)
	if r.Address != merchantWallet || r.CollectionMode != CollectionModeMerchant || r.ProviderName != "tenant_provided_wallet" {
		t.Fatalf("expected the merchant's wallet, got %+v", r)
	}

	// The wallet holds one open reservation at a time.
	if _, err := s.GetDepositInstructions(ctx, tenantID, corridorID); !errors.Is(err, ErrAddressInUse) {
		t.Fatalf("expected ErrAddressInUse for a second open reservation, got %v", err)
	}
}

func TestReserveAddress_MerchantModeNeverFallsBack(t *testing.T) {
	pool := openTestPool(t)
	fallback := &fakeCollectionProvider{name: "fallback-" + uuid.NewString()[:8], enabled: true, custody: CustodyTypeSelf,
		address: ProviderAddress{Address: randomEVMAddress(t)}}
	s, corridorID := merchantCorridor(t, pool, fallback)
	tenantID := createTestTenant(t, pool)
	ctx := context.Background()

	// Merchant mode on with only a Tron wallet: USDT on ethereum has nowhere
	// to go, and must not quietly land on our address instead.
	if _, err := pool.Exec(ctx,
		`INSERT INTO treasury_tenant_collection_modes (tenant_id, crypto_asset, mode) VALUES ($1, 'USDT', 'merchant')`, tenantID); err != nil {
		t.Fatalf("set mode: %v", err)
	}
	if _, err := s.GetDepositInstructions(ctx, tenantID, corridorID); !errors.Is(err, ErrMerchantWalletNotConfigured) {
		t.Fatalf("expected ErrMerchantWalletNotConfigured, got %v", err)
	}
	if _, merchant, err := s.MerchantDepositAddress(ctx, tenantID, "USDT", "ethereum"); !merchant || !errors.Is(err, ErrMerchantWalletNotConfigured) {
		t.Fatalf("expected the pre-check to report the missing wallet, got merchant=%v err=%v", merchant, err)
	}
}

func TestListOpenWatchableReservations_WatchWindow(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	_, corridorID := setupCorridor(t, pool)
	tenantID := createTestTenant(t, pool)
	ctx := context.Background()

	reserve := func(age time.Duration) uuid.UUID {
		var id uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO treasury_address_reservations
			   (tenant_id, corridor_id, provider_name, custody_type, crypto_asset, crypto_network, address, status, reserved_at)
			 VALUES ($1, $2, 'tenant_provided_wallet', 'tenant_provided', 'USDT', 'ethereum', $3, 'reserved', now() - make_interval(secs => $4))
			 RETURNING id`,
			tenantID, corridorID, randomEVMAddress(t), int64(age/time.Second),
		).Scan(&id); err != nil {
			t.Fatalf("insert reservation: %v", err)
		}
		releaseReservationOnCleanup(t, s, id)
		return id
	}
	deposit := func(id uuid.UUID, status string) {
		if _, err := pool.Exec(ctx,
			`INSERT INTO treasury_deposits (reservation_id, status, crypto_asset, crypto_network, amount, tx_reference, detected_at)
			 VALUES ($1, $2, 'USDT', 'ethereum', 1, $3, now())`, id, status, "tx-"+uuid.NewString()); err != nil {
			t.Fatalf("insert deposit: %v", err)
		}
	}

	fresh := reserve(time.Minute)
	staleUnpaid := reserve(48 * time.Hour)
	staleDetected := reserve(48 * time.Hour)
	deposit(staleDetected, "detected")
	confirmed := reserve(time.Minute)
	deposit(confirmed, "confirmed")

	watched := func(maxAge time.Duration) map[uuid.UUID]bool {
		list, err := s.listOpenWatchableReservations(ctx, maxAge)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		out := map[uuid.UUID]bool{}
		for _, r := range list {
			out[r.ID] = true
		}
		return out
	}

	w := watched(24 * time.Hour)
	if !w[fresh] || w[staleUnpaid] || !w[staleDetected] || w[confirmed] {
		t.Fatalf("24h window: fresh=%v staleUnpaid=%v staleDetected=%v confirmed=%v",
			w[fresh], w[staleUnpaid], w[staleDetected], w[confirmed])
	}
	if w := watched(0); !w[staleUnpaid] || w[confirmed] {
		t.Fatalf("no window: expected the stale unpaid address watched and the confirmed one not, got %v %v", w[staleUnpaid], w[confirmed])
	}
}

func TestListenForNewReservations_WakesWatcher(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	_, corridorID := setupCorridor(t, pool)
	tenantID := createTestTenant(t, pool)
	w := &Watcher{store: s, wake: make(chan struct{}, 1)}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ListenForNewReservations(ctx, pool, w)

	// Give LISTEN a moment to register, then issue an address.
	time.Sleep(300 * time.Millisecond)
	var id uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO treasury_address_reservations
		   (tenant_id, corridor_id, provider_name, custody_type, crypto_asset, crypto_network, address, status)
		 VALUES ($1, $2, 'tenant_provided_wallet', 'tenant_provided', 'USDT', 'ethereum', $3, 'reserved') RETURNING id`,
		tenantID, corridorID, randomEVMAddress(t),
	).Scan(&id); err != nil {
		t.Fatalf("insert reservation: %v", err)
	}
	releaseReservationOnCleanup(t, s, id)

	select {
	case <-w.wake:
	case <-time.After(3 * time.Second):
		t.Fatal("expected the watcher to be woken when an address was issued")
	}
}

func TestWatcherWake_Coalesces(t *testing.T) {
	w := &Watcher{wake: make(chan struct{}, 1)}
	w.Wake()
	w.Wake() // must not block
	<-w.wake
	select {
	case <-w.wake:
		t.Fatal("expected wakes to coalesce into one")
	default:
	}
	(&Watcher{}).Wake() // a Watcher without a wake channel is a no-op
}
