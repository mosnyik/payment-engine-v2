package treasury

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// A value produced by v1's encryptAES256 (Node aes-256-gcm) for the test
// mnemonic: the same .env values must work in v2.
const (
	v1SeedKeyHex    = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	v1SeedEncrypted = "wmnO99+fr2VN515p:ksyXu03QmfMlU/qGtEK60w==:MNLSLWlpPe8u9Ov+UFh4aMBoqdwXaY5mJk0vwM9jyGO0eAuwxz/0a0URuwOs2kY0guoHZE1IbsvG0yNE2PKMv0IYiHFxmj2lAPKUc+4dGJuCuiuU9mbPhK5EF55S"
)

func TestLoadHDWalletSeed_V1EnvValues(t *testing.T) {
	pool := openTestPool(t)
	key, _ := hex.DecodeString(v1SeedKeyHex)

	s := New(pool, corridor.New(pool), Config{})
	if err := s.LoadHDWalletSeed(v1SeedEncrypted, key); err != nil {
		t.Fatalf("load v1 value: %v", err)
	}
	defer s.Close()
	direct, _ := wallet.NewSeed(hdWalletTestMnemonic)
	defer direct.Close()
	want, _ := wallet.DeriveAddressAtAccount(direct, wallet.Ethereum, 0, 0)
	pw, err := s.GetPlatformHDWallet()
	if err != nil {
		t.Fatalf("platform wallet: %v", err)
	}
	if pw.MainAddresses[wallet.Ethereum] != want {
		t.Fatalf("expected main address %s from the v1 seed, got %s", want, pw.MainAddresses[wallet.Ethereum])
	}
	if pw.GasAddresses[wallet.Ethereum] == want || pw.GasAddresses[wallet.Ethereum] == "" {
		t.Fatalf("expected a separate gas address, got %q", pw.GasAddresses[wallet.Ethereum])
	}

	wrong := New(pool, corridor.New(pool), Config{})
	if err := wrong.LoadHDWalletSeed(v1SeedEncrypted, hdWalletTestEncryptionKey); err == nil {
		t.Fatalf("expected a wrong key to fail")
	}
	if wrong.HDWalletEnabled() {
		t.Fatalf("expected HD to stay off after a failed load")
	}
	if err := wrong.LoadHDWalletSeed("", key); !errors.Is(err, ErrHDWalletNotInitialized) {
		t.Fatalf("expected ErrHDWalletNotInitialized for an empty value, got %v", err)
	}
	if _, err := EncryptHDSeed("not a real mnemonic", key); !errors.Is(err, ErrInvalidMnemonic) {
		t.Fatalf("expected ErrInvalidMnemonic, got %v", err)
	}
}

// The key a sweep signs with belongs to the address, on every chain — the
// old code derived from the platform account and signed for a different,
// empty address.
func TestPrivateKeyForAddress_MatchesTenantAddressOnEveryChain(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	tenantID := createTestTenant(t, pool)
	platform, _ := s.GetPlatformHDWallet()

	for _, chain := range hdChains {
		addr, err := s.allocateOrReuseAddress(ctx, tenantID, chain)
		if err != nil {
			t.Fatalf("%s: allocate: %v", chain, err)
		}
		priv, err := s.privateKeyForAddress(ctx, chain, addr)
		if err != nil {
			t.Fatalf("%s: key: %v", chain, err)
		}
		if got, _ := wallet.DeriveAddressFromKey(priv, chain); got != addr {
			t.Fatalf("%s: key gives %s, want %s", chain, got, addr)
		}
		oldKey, _ := s.seed.DerivePrivateKey(chain, 0)
		if old, _ := wallet.DeriveAddressFromKey(oldKey, chain); old == addr {
			t.Fatalf("%s: expected the tenant address not to be the platform account's", chain)
		}
		dest, err := s.sweepDestination(ctx, chain, addr)
		if err != nil || dest != platform.MainAddresses[chain] {
			t.Fatalf("%s: expected sweep to the platform main address %s, got %s (%v)", chain, platform.MainAddresses[chain], dest, err)
		}
	}
}

func TestPrivateKeyForAddress_FailsClosedOnMismatch(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	tenantID := createTestTenant(t, pool)

	addr, err := s.allocateOrReuseAddress(ctx, tenantID, wallet.Ethereum)
	if err != nil {
		t.Fatalf("allocate: %v", err)
	}
	// Corrupt the stored index: the re-derived key no longer matches.
	if _, err := pool.Exec(ctx,
		`UPDATE derived_addresses SET derivation_index = derivation_index + 1000 WHERE chain = 'ethereum' AND address = $1`, addr,
	); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	if _, err := s.privateKeyForAddress(ctx, wallet.Ethereum, addr); err == nil {
		t.Fatalf("expected a mismatched key to be refused")
	}
}

func newMnemonic(t *testing.T) string {
	t.Helper()
	m, err := wallet.GenerateMnemonic()
	if err != nil {
		t.Fatalf("generate mnemonic: %v", err)
	}
	return m
}

func mainAddress(t *testing.T, mnemonic string, chain wallet.Chain, index uint32) string {
	t.Helper()
	seed, err := wallet.NewSeed(mnemonic)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	defer seed.Close()
	addr, err := wallet.DeriveAddressAtAccount(seed, chain, 0, index)
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	return addr
}

func TestTenantHDParent_SetReplaceReactivateClear(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	tenantID := createTestTenant(t, pool)
	platform, _ := s.GetPlatformHDWallet()

	view, err := s.GetTenantHDParent(ctx, tenantID)
	if err != nil || view.Source != HDParentSourcePlatform || view.SweepAddresses[wallet.Tron] != platform.MainAddresses[wallet.Tron] {
		t.Fatalf("expected the platform parent by default, got %+v (%v)", view, err)
	}
	platformAddr, err := s.allocateOrReuseAddress(ctx, tenantID, wallet.Ethereum)
	if err != nil {
		t.Fatalf("allocate platform-branch: %v", err)
	}

	// Parent A: addresses from index 1, sweeps to A's main (index 0).
	mnemonicA := newMnemonic(t)
	view, err = s.SetTenantHDParent(ctx, tenantID, "  "+strings.ToUpper(mnemonicA)+"\n")
	if err != nil {
		t.Fatalf("set parent A: %v", err)
	}
	if view.Source != HDParentSourceTenant || view.SetAt == nil || view.SweepAddresses[wallet.Ethereum] != mainAddress(t, mnemonicA, wallet.Ethereum, 0) {
		t.Fatalf("unexpected view %+v", view)
	}
	var ciphertext string
	if err := pool.QueryRow(ctx, `SELECT mnemonic_ciphertext FROM treasury_hd_parents WHERE tenant_id = $1 AND active`, tenantID).Scan(&ciphertext); err != nil {
		t.Fatalf("load ciphertext: %v", err)
	}
	if strings.Contains(ciphertext, strings.Fields(mnemonicA)[0]) {
		t.Fatalf("expected the mnemonic stored encrypted")
	}

	addrA, err := s.allocateOrReuseAddress(ctx, tenantID, wallet.Ethereum)
	if err != nil {
		t.Fatalf("allocate under A: %v", err)
	}
	if addrA != mainAddress(t, mnemonicA, wallet.Ethereum, 1) {
		t.Fatalf("expected A's index-1 address, got %s", addrA)
	}
	if dest, _ := s.sweepDestination(ctx, wallet.Ethereum, addrA); dest != mainAddress(t, mnemonicA, wallet.Ethereum, 0) {
		t.Fatalf("expected A's address to sweep to A's main, got %s", dest)
	}
	btcA, err := s.allocateOrReuseAddress(ctx, tenantID, wallet.Bitcoin)
	if err != nil || btcA != mainAddress(t, mnemonicA, wallet.Bitcoin, 1) {
		t.Fatalf("expected A's bitcoin index-1 address, got %s (%v)", btcA, err)
	}

	// Parent B replaces A: new addresses come from B; A's still resolve.
	mnemonicB := newMnemonic(t)
	if _, err := s.SetTenantHDParent(ctx, tenantID, mnemonicB); err != nil {
		t.Fatalf("set parent B: %v", err)
	}
	addrB, err := s.allocateOrReuseAddress(ctx, tenantID, wallet.Ethereum)
	if err != nil || addrB != mainAddress(t, mnemonicB, wallet.Ethereum, 1) {
		t.Fatalf("expected B's index-1 address, got %s (%v)", addrB, err)
	}
	s2 := New(pool, corridor.New(pool), Config{}) // fresh process: no cached parents
	storeWithSeed(t, s2)
	for addr, want := range map[string]string{
		addrA: mainAddress(t, mnemonicA, wallet.Ethereum, 0),
		addrB: mainAddress(t, mnemonicB, wallet.Ethereum, 0),
	} {
		priv, err := s2.privateKeyForAddress(ctx, wallet.Ethereum, addr)
		if err != nil {
			t.Fatalf("key for %s: %v", addr, err)
		}
		if got, _ := wallet.DeriveAddressFromKey(priv, wallet.Ethereum); got != addr {
			t.Fatalf("key for %s gives %s", addr, got)
		}
		if dest, _ := s2.sweepDestination(ctx, wallet.Ethereum, addr); dest != want {
			t.Fatalf("expected %s to sweep to %s, got %s", addr, want, dest)
		}
	}

	// A again: reactivated, and its free address is reused.
	if _, err := s.SetTenantHDParent(ctx, tenantID, mnemonicA); err != nil {
		t.Fatalf("set parent A again: %v", err)
	}
	if again, _ := s.allocateOrReuseAddress(ctx, tenantID, wallet.Ethereum); again != addrA {
		t.Fatalf("expected A's free address %s reused, got %s", addrA, again)
	}
	var parents int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM treasury_hd_parents WHERE tenant_id = $1`, tenantID).Scan(&parents)
	if parents != 2 {
		t.Fatalf("expected 2 stored parents, got %d", parents)
	}

	// Clear: back to the platform branch.
	view, err = s.ClearTenantHDParent(ctx, tenantID)
	if err != nil || view.Source != HDParentSourcePlatform {
		t.Fatalf("clear: %+v %v", view, err)
	}
	if back, _ := s.allocateOrReuseAddress(ctx, tenantID, wallet.Ethereum); back != platformAddr {
		t.Fatalf("expected the platform-branch address %s back, got %s", platformAddr, back)
	}
}

func TestSetTenantHDParent_Refusals(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	tenantA, tenantB := createTestTenant(t, pool), createTestTenant(t, pool)

	off := New(pool, corridor.New(pool), Config{})
	if _, err := off.SetTenantHDParent(ctx, tenantA, newMnemonic(t)); !errors.Is(err, ErrHDWalletNotInitialized) {
		t.Fatalf("expected ErrHDWalletNotInitialized without a seed, got %v", err)
	}

	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	if _, err := s.SetTenantHDParent(ctx, tenantA, "abandon abandon abandon"); !errors.Is(err, ErrInvalidMnemonic) {
		t.Fatalf("expected ErrInvalidMnemonic, got %v", err)
	}
	if _, err := s.SetTenantHDParent(ctx, tenantA, hdWalletTestMnemonic); !errors.Is(err, ErrHDParentInUse) {
		t.Fatalf("expected the platform seed refused, got %v", err)
	}
	if _, err := s.SetTenantHDParent(ctx, uuid.New(), newMnemonic(t)); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("expected ErrTenantNotFound, got %v", err)
	}
	shared := newMnemonic(t)
	if _, err := s.SetTenantHDParent(ctx, tenantA, shared); err != nil {
		t.Fatalf("set for A: %v", err)
	}
	if _, err := s.SetTenantHDParent(ctx, tenantB, shared); !errors.Is(err, ErrHDParentInUse) {
		t.Fatalf("expected one mnemonic not to serve two tenants, got %v", err)
	}
	if _, err := s.SetTenantHDParent(ctx, tenantA, shared); err != nil {
		t.Fatalf("expected re-setting the same parent to be a no-op, got %v", err)
	}
}

// Concurrent sessions for one tenant each get their own address: one
// address never serves two open payments, and a loser of the race on a
// free address is given another instead of failing.
func TestReserveAddress_ConcurrentHDReservationsGetDistinctAddresses(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	cs := corridor.New(pool)
	corridorID, err := cs.UpsertCorridor(ctx, corridor.UpsertCorridorInput{
		CryptoAsset: "TST_HD_" + uuid.NewString()[:8], CryptoNetwork: string(wallet.Ethereum), FiatCurrency: "TSTUSD",
		Active: true, TravelRuleWindow: time.Hour, ComplianceHoldTimeout: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("corridor: %v", err)
	}
	if _, err := cs.UpsertProviderBinding(ctx, corridorID, corridor.ProviderTypeCollection, "self_custody_wallet", 1, true, nil); err != nil {
		t.Fatalf("binding: %v", err)
	}
	s := New(pool, cs, Config{})
	storeWithSeed(t, s)
	tenantID := createTestTenant(t, pool)

	// Two free addresses to fight over, so the race is real.
	for i := 0; i < 2; i++ {
		r, err := s.ReserveAddress(ctx, tenantID, corridorID)
		if err != nil {
			t.Fatalf("warm-up reserve: %v", err)
		}
		if err := s.ReleaseReservation(ctx, r.ID); err != nil {
			t.Fatalf("release: %v", err)
		}
	}

	const n = 6
	var wg sync.WaitGroup
	var mu sync.Mutex
	got := map[string]int{}
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			r, err := s.ReserveAddress(ctx, tenantID, corridorID)
			if err != nil {
				t.Errorf("reserve: %v", err)
				return
			}
			releaseReservationOnCleanup(t, s, r.ID)
			mu.Lock()
			got[r.Address]++
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	if len(got) != n {
		t.Fatalf("expected %d distinct addresses, got %v", n, got)
	}
}
