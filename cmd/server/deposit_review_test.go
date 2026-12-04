package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/platform/adminauth"
	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// POST /v2/admin/sessions/{id}/deposit-review: ops' verdict on a session
// whose Bitcoin payment was replaced by fee.
func TestDepositReviewEndpoint(t *testing.T) {
	cfg := testConfig(t)
	ctx := context.Background()
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(pool.Close)
	stores, err := buildStores(ctx, cfg, pool)
	if err != nil {
		t.Fatalf("build stores: %v", err)
	}
	router, err := buildRouter(cfg, stores)
	if err != nil {
		t.Fatalf("build router: %v", err)
	}
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	client := srv.Client()

	tenantID, err := stores.tenant.CreateTenant(ctx, "Deposit Review Test "+uuid.NewString())
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	fiatCurrency := "TST" + uuid.NewString()[:8]
	corridorID, err := stores.corridor.UpsertCorridor(ctx, corridor.UpsertCorridorInput{
		CryptoAsset: "USDT", CryptoNetwork: string(wallet.Ethereum), FiatCurrency: fiatCurrency,
		Active: true, TravelRuleWindow: time.Hour, ComplianceHoldTimeout: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("upsert corridor: %v", err)
	}
	if err := stores.tenant.SetCorridorEntitlement(ctx, tenantID, corridorID, true); err != nil {
		t.Fatalf("set corridor entitlement: %v", err)
	}
	if err := stores.rate.SetSystemRate(ctx, fiatCurrency, decimal.NewFromInt(1000), decimal.Zero, decimal.Zero); err != nil {
		t.Fatalf("set system rate: %v", err)
	}
	if _, err := stores.rate.ComputeAndPersistCurrentRate(ctx, fiatCurrency); err != nil {
		t.Fatalf("compute current rate: %v", err)
	}
	if err := stores.treasury.RegisterTenantCustomWallet(ctx, tenantID, wallet.Ethereum, uniqueEVMAddress(t), ""); err != nil {
		t.Fatalf("register wallet: %v", err)
	}
	stores.treasury.RegisterCollectionProvider(platformTestCollection{})
	if _, err := stores.corridor.UpsertProviderBinding(ctx, corridorID, corridor.ProviderTypeCollection, platformTestCollectionName, 1, true, nil); err != nil {
		t.Fatalf("upsert collection binding: %v", err)
	}

	adminStore := adminauth.New(pool, cfg.AdminSessionTTL)
	adminEmail := "deposit-review-" + uuid.NewString() + "@sirfi.test"
	adminID, err := adminStore.CreateAdmin(ctx, adminEmail, "correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("provision admin: %v", err)
	}
	var login struct {
		Token string `json:"token"`
	}
	if resp := doJSON(t, client, http.MethodPost, srv.URL+"/v2/admin/login", "", map[string]string{
		"email": adminEmail, "password": "correct-horse-battery-staple",
	}, &login); resp.StatusCode != http.StatusOK {
		t.Fatalf("admin login: %d", resp.StatusCode)
	}

	// A pending session (no screening vendor -> hold -> approved), then its
	// deposit replaced by a transaction that pays some other address.
	sess, err := stores.session.CreateSession(ctx, tenantID, "USDT", string(wallet.Ethereum), fiatCurrency, decimal.NewFromInt(100), nil, "")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	sess, err = stores.session.ResolveComplianceHold(ctx, sess.ID, adminID, true, "ok")
	if err != nil {
		t.Fatalf("approve hold: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO treasury_deposits
		   (reservation_id, status, crypto_asset, crypto_network, amount, tx_reference, detected_at, replaced_by_tx, replaced_at)
		 SELECT r.id, 'replaced', r.crypto_asset, r.crypto_network, 0.1, $2, now(), $3, now()
		 FROM treasury_address_reservations r WHERE r.id = $1`,
		*sess.DepositReservationID, "orig-"+uuid.NewString(), "repl-"+uuid.NewString(),
	); err != nil {
		t.Fatalf("insert replaced deposit: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET status = 'deposit_review' WHERE id = $1`, sess.ID); err != nil {
		t.Fatalf("set deposit_review: %v", err)
	}

	url := srv.URL + "/v2/admin/sessions/" + sess.ID.String() + "/deposit-review"
	post := func(body map[string]any, out any) int {
		resp := doJSON(t, client, http.MethodPost, url, login.Token, body, out)
		return resp.StatusCode
	}

	if code := post(map[string]any{"verdict": "maybe", "reason": "x"}, nil); code != http.StatusBadRequest {
		t.Fatalf("bad verdict: expected 400, got %d", code)
	}
	if code := post(map[string]any{"verdict": "reject"}, nil); code != http.StatusBadRequest {
		t.Fatalf("missing reason: expected 400, got %d", code)
	}
	if code := post(map[string]any{"verdict": "accept", "reason": "x"}, nil); code != http.StatusUnprocessableEntity {
		t.Fatalf("accept of a replacement paying elsewhere: expected 422, got %d", code)
	}

	var out struct {
		Status string `json:"status"`
	}
	if code := post(map[string]any{"verdict": "reject", "reason": "payment redirected"}, &out); code != http.StatusOK {
		t.Fatalf("reject: expected 200, got %d", code)
	}
	if out.Status != "rejected" {
		t.Fatalf("expected rejected, got %s", out.Status)
	}
	if code := post(map[string]any{"verdict": "reject", "reason": "again"}, nil); code != http.StatusConflict {
		t.Fatalf("second verdict: expected 409, got %d", code)
	}
}
