package treasury

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// modeCorridor is a corridor on ethereum bound to one collection provider.
func modeCorridor(t *testing.T, cs *corridor.Store, provider string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	corridorID, err := cs.UpsertCorridor(ctx, corridor.UpsertCorridorInput{
		CryptoAsset: "TST_MODE_" + uuid.NewString()[:8], CryptoNetwork: string(wallet.Ethereum), FiatCurrency: "TSTUSD",
		Active: true, TravelRuleWindow: time.Hour, ComplianceHoldTimeout: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("corridor: %v", err)
	}
	if _, err := cs.UpsertProviderBinding(ctx, corridorID, corridor.ProviderTypeCollection, provider, 1, true, nil); err != nil {
		t.Fatalf("binding: %v", err)
	}
	return corridorID
}

// Who ends up with the crypto decides the mode: the tenant for its own
// wallet and for its own parent mnemonic, us for a platform-seed address.
func TestReserveAddress_CollectionModeFollowsWhoGetsTheCrypto(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	cs := corridor.New(pool)
	s := New(pool, cs, Config{})
	storeWithSeed(t, s)

	reserve := func(tenantID, corridorID uuid.UUID) *DepositInstructions {
		t.Helper()
		in, err := s.GetDepositInstructions(ctx, tenantID, corridorID)
		if err != nil {
			t.Fatalf("reserve: %v", err)
		}
		releaseReservationOnCleanup(t, s, in.ReservationID)
		return in
	}

	// Platform seed (no tenant parent): ours, we pay out.
	hdCorridor := modeCorridor(t, cs, "self_custody_wallet")
	platformTenant := createTestTenant(t, pool)
	if got := reserve(platformTenant, hdCorridor).CollectionMode; got != CollectionModePlatform {
		t.Fatalf("platform-seed HD address: expected %q, got %q", CollectionModePlatform, got)
	}

	// The tenant's own parent mnemonic: swept to the tenant, the tenant pays.
	parentTenant := createTestTenant(t, pool)
	if _, err := s.SetTenantHDParent(ctx, parentTenant, newMnemonic(t)); err != nil {
		t.Fatalf("set parent: %v", err)
	}
	if got := reserve(parentTenant, hdCorridor).CollectionMode; got != CollectionModeTenant {
		t.Fatalf("tenant-parent HD address: expected %q, got %q", CollectionModeTenant, got)
	}

	// The tenant's own registered wallet: already the tenant's.
	walletCorridor := modeCorridor(t, cs, "tenant_provided_wallet")
	walletTenant := createTestTenant(t, pool)
	if err := s.RegisterTenantCustomWallet(ctx, walletTenant, wallet.Ethereum, randomEVMAddress(t), ""); err != nil {
		t.Fatalf("register wallet: %v", err)
	}
	first := reserve(walletTenant, walletCorridor)
	if first.CollectionMode != CollectionModeTenant {
		t.Fatalf("tenant wallet: expected %q, got %q", CollectionModeTenant, first.CollectionMode)
	}

	// While that wallet waits on a payment, a second session can't have it.
	if _, err := s.ReserveAddress(ctx, walletTenant, walletCorridor); !errors.Is(err, ErrAddressInUse) {
		t.Fatalf("expected ErrAddressInUse for the busy tenant wallet, got %v", err)
	}
	if err := s.ReleaseReservation(ctx, first.ReservationID); err != nil {
		t.Fatalf("release: %v", err)
	}
	if again := reserve(walletTenant, walletCorridor); again.CollectionMode != CollectionModeTenant {
		t.Fatalf("expected the freed wallet reserved again in tenant mode, got %q", again.CollectionMode)
	}
}
