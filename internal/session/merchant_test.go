package session_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/compliance"
	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/session"
	"github.com/sirfi/payment-engine-v2/internal/treasury"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// merchantMode turns on merchant collection of USDT for the env's tenant,
// into a fresh Ethereum wallet, and returns that wallet.
func merchantMode(t *testing.T, env *testEnv) string {
	t.Helper()
	ts := treasury.New(env.pool, corridor.New(env.pool), treasury.Config{})
	address := uniqueEVMAddress(t)
	phone := "+2348012345678"
	if _, err := ts.UpdateMerchantCollection(context.Background(), env.tenantID, treasury.MerchantCollectionUpdate{
		Modes:         map[string]string{"USDT": treasury.CollectionModeMerchant},
		WhatsAppPhone: &phone,
		Wallets:       map[wallet.Chain]string{wallet.Ethereum: address},
	}); err != nil {
		t.Fatalf("enable merchant mode: %v", err)
	}
	return address
}

func reservationStatus(t *testing.T, env *testEnv, sess *session.Session) string {
	t.Helper()
	var status string
	if err := env.pool.QueryRow(context.Background(),
		`SELECT status FROM treasury_address_reservations WHERE id = $1`, *sess.DepositReservationID,
	).Scan(&status); err != nil {
		t.Fatalf("load reservation: %v", err)
	}
	return status
}

func TestCreateSession_MerchantModePaysIntoTenantWallet(t *testing.T) {
	env := setupTestEnv(t, "always-approve", compliance.Decision{Approved: true, Reason: "ok"})
	plain := env.createSession(t, decimal.NewFromInt(100))
	if plain.CollectionMode != treasury.CollectionModePlatform {
		t.Fatalf("expected platform mode before merchant mode is on, got %q", plain.CollectionMode)
	}

	address := merchantMode(t, env)
	sess, err := env.createSessionWith(t, "")
	if err != nil {
		t.Fatalf("create merchant session: %v", err)
	}
	if sess.Status != session.StatusPending || sess.CollectionMode != treasury.CollectionModeMerchant {
		t.Fatalf("expected a pending merchant session, got %s / %q", sess.Status, sess.CollectionMode)
	}
	if sess.DepositInstructions == nil || sess.DepositInstructions.Address != address {
		t.Fatalf("expected the deposit address to be the merchant's wallet %s, got %+v", address, sess.DepositInstructions)
	}
	if got, _ := env.session.GetSession(context.Background(), sess.ID); got.CollectionMode != treasury.CollectionModeMerchant {
		t.Fatalf("expected collection_mode stored, got %q", got.CollectionMode)
	}
}

func TestCreateSession_MerchantWalletTakesOneSessionAtATime(t *testing.T) {
	env := setupTestEnv(t, "always-approve", compliance.Decision{Approved: true, Reason: "ok"})
	merchantMode(t, env)

	first, err := env.createSessionWith(t, "")
	if err != nil {
		t.Fatalf("first session: %v", err)
	}
	before := countSessions(t, env.pool, env)
	if _, err := env.createSessionWith(t, ""); !errors.Is(err, session.ErrDepositAddressInUse) {
		t.Fatalf("expected ErrDepositAddressInUse while the first waits for payment, got %v", err)
	}
	if after := countSessions(t, env.pool, env); after != before {
		t.Fatalf("expected no session row for the refused request, count %d -> %d", before, after)
	}

	// The first one expires unpaid: its reservation is released and the
	// wallet takes the next session.
	backdateSessionCreatedAt(t, env, first.ID, session.SessionTTL+time.Minute)
	runTTLSweep(t, env)
	if got, _ := env.session.GetSession(context.Background(), first.ID); got.Status != session.StatusExpired {
		t.Fatalf("expected the first session expired, got %s", got.Status)
	}
	if status := reservationStatus(t, env, first); status != "released" {
		t.Fatalf("expected the expired merchant session's reservation released, got %s", status)
	}
	if _, err := env.createSessionWith(t, ""); err != nil {
		t.Fatalf("expected the wallet free again after expiry, got %v", err)
	}
}

// Concurrent requests for one merchant wallet: exactly one gets it.
func TestCreateSession_MerchantWalletConcurrentRequests(t *testing.T) {
	env := setupTestEnv(t, "always-approve", compliance.Decision{Approved: true, Reason: "ok"})
	merchantMode(t, env)

	const n = 6
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, inUse := 0, 0
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := env.createSessionWith(t, "")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, session.ErrDepositAddressInUse):
				inUse++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if ok != 1 || inUse != n-1 {
		t.Fatalf("expected exactly one session to get the wallet, got %d ok / %d in use", ok, inUse)
	}
	var pending int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM sessions WHERE tenant_id = $1 AND status = 'pending'`, env.tenantID,
	).Scan(&pending); err != nil {
		t.Fatalf("count pending: %v", err)
	}
	if pending != 1 {
		t.Fatalf("expected one pending session, got %d", pending)
	}
	var screening int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM sessions WHERE tenant_id = $1 AND status = 'screening'`, env.tenantID,
	).Scan(&screening); err != nil {
		t.Fatalf("count screening: %v", err)
	}
	if screening != 0 {
		t.Fatalf("expected no session left screening, got %d", screening)
	}
}

func TestCreateSession_MerchantModeWithoutWalletRefused(t *testing.T) {
	env := setupTestEnv(t, "always-approve", compliance.Decision{Approved: true, Reason: "ok"})
	// Merchant mode for USDT but the tenant's only wallet is on Tron, and
	// this corridor is USDT on Ethereum.
	if _, err := env.pool.Exec(context.Background(),
		`DELETE FROM treasury_tenant_custom_wallets WHERE tenant_id = $1`, env.tenantID); err != nil {
		t.Fatalf("clear wallets: %v", err)
	}
	if _, err := env.pool.Exec(context.Background(),
		`INSERT INTO treasury_tenant_collection_modes (tenant_id, crypto_asset, mode) VALUES ($1, 'USDT', 'merchant')`, env.tenantID); err != nil {
		t.Fatalf("set mode: %v", err)
	}
	before := countSessions(t, env.pool, env)
	if _, err := env.createSessionWith(t, ""); !errors.Is(err, session.ErrMerchantWalletNotConfigured) {
		t.Fatalf("expected ErrMerchantWalletNotConfigured, got %v", err)
	}
	if after := countSessions(t, env.pool, env); after != before {
		t.Fatalf("expected no session created, count %d -> %d", before, after)
	}
}
