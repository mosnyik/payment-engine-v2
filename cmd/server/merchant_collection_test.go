package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/platform/adminauth"
	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/platform/gateway"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// Merchant collection over HTTP: the admin settings endpoint, the session
// error codes it leads to, and the new public/admin routes.
func TestMerchantCollectionOverHTTP(t *testing.T) {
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

	tenantID, err := stores.tenant.CreateTenant(ctx, "Merchant Collection HTTP "+uuid.NewString())
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	if err := stores.tenant.ApproveKYB(ctx, tenantID); err != nil {
		t.Fatalf("approve kyb: %v", err)
	}
	apiKey, hmacSecret, err := stores.tenant.IssueAPIKey(ctx, tenantID)
	if err != nil {
		t.Fatalf("issue api key: %v", err)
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
		t.Fatalf("entitle: %v", err)
	}
	if err := stores.rate.SetSystemRate(ctx, fiatCurrency, decimal.NewFromInt(1000), decimal.Zero, decimal.Zero); err != nil {
		t.Fatalf("set system rate: %v", err)
	}
	if _, err := stores.rate.ComputeAndPersistCurrentRate(ctx, fiatCurrency); err != nil {
		t.Fatalf("compute current rate: %v", err)
	}

	adminStore := adminauth.New(pool, cfg.AdminSessionTTL)
	adminEmail := "merchant-collection-" + uuid.NewString() + "@sirfi.test"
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

	createSession := func() (int, map[string]any) {
		body, _ := json.Marshal(map[string]string{
			"crypto_asset": "USDT", "crypto_network": string(wallet.Ethereum),
			"fiat_currency": fiatCurrency, "fiat_amount": "100.00",
		})
		ts := jsonNumberString(time.Now().UnixMilli())
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v2/sessions", bytes.NewReader(body))
		req.Header.Set("X-API-Key", apiKey)
		req.Header.Set("X-Timestamp", ts)
		req.Header.Set("X-Signature", gateway.Sign(hmacSecret, http.MethodPost, "/v2/sessions", ts, body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("create session: %v", err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	settingsURL := srv.URL + "/v2/admin/tenants/" + tenantID.String() + "/merchant-collection"

	// Invalid settings: 400 listing every problem, nothing saved.
	var bad struct {
		Problems []string `json:"problems"`
	}
	if resp := doJSON(t, client, http.MethodPut, settingsURL, login.Token, map[string]any{
		"collection_modes": map[string]string{"USDT": "merchant"},
	}, &bad); resp.StatusCode != http.StatusBadRequest || len(bad.Problems) != 2 {
		t.Fatalf("invalid settings: expected 400 with 2 problems, got %d %v", resp.StatusCode, bad.Problems)
	}

	// Merchant mode on (set directly) with no wallet: session creation is
	// refused with a stable code before any session exists.
	if _, err := pool.Exec(ctx, `INSERT INTO treasury_tenant_collection_modes (tenant_id, crypto_asset, mode) VALUES ($1, 'USDT', 'merchant')`, tenantID); err != nil {
		t.Fatalf("set mode: %v", err)
	}
	if code, out := createSession(); code != http.StatusUnprocessableEntity || out["code"] != "merchant_wallet_not_configured" {
		t.Fatalf("expected 422 merchant_wallet_not_configured, got %d %v", code, out)
	}

	merchantWallet := uniqueEVMAddress(t)
	var settings struct {
		CollectionModes map[string]string `json:"collection_modes"`
		WhatsAppPhone   string            `json:"whatsapp_phone"`
		Wallets         map[string]string `json:"wallets"`
	}
	if resp := doJSON(t, client, http.MethodPut, settingsURL, login.Token, map[string]any{
		"collection_modes": map[string]string{"USDT": "merchant"},
		"whatsapp_phone":   "+234 801 234 5678",
		"wallets":          map[string]string{"ethereum": merchantWallet},
	}, &settings); resp.StatusCode != http.StatusOK {
		t.Fatalf("valid settings: expected 200, got %d", resp.StatusCode)
	}
	if settings.CollectionModes["USDT"] != "merchant" || settings.WhatsAppPhone != "+2348012345678" || settings.Wallets["ethereum"] != merchantWallet {
		t.Fatalf("unexpected settings %+v", settings)
	}
	if resp := doJSON(t, client, http.MethodGet, settingsURL, login.Token, nil, &settings); resp.StatusCode != http.StatusOK || settings.Wallets["ethereum"] != merchantWallet {
		t.Fatalf("get settings: %d %+v", resp.StatusCode, settings)
	}

	// A merchant session waiting for payment holds the wallet: the next
	// request gets 409. (No screening vendor here, so approve the hold.)
	sess, err := stores.session.CreateSession(ctx, tenantID, "USDT", string(wallet.Ethereum), fiatCurrency, decimal.NewFromInt(100), nil, "")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if sess, err = stores.session.ResolveComplianceHold(ctx, sess.ID, adminID, true, "ok"); err != nil {
		t.Fatalf("approve hold: %v", err)
	}
	if sess.CollectionMode != "merchant" || sess.DepositInstructions.Address != merchantWallet {
		t.Fatalf("expected a merchant session on %s, got %q on %+v", merchantWallet, sess.CollectionMode, sess.DepositInstructions)
	}
	if code, out := createSession(); code != http.StatusConflict || out["code"] != "deposit_address_in_use" {
		t.Fatalf("expected 409 deposit_address_in_use, got %d %v", code, out)
	}
	var adminView struct {
		CollectionMode string `json:"collection_mode"`
	}
	if resp := doJSON(t, client, http.MethodGet, srv.URL+"/v2/admin/sessions/"+sess.ID.String(), login.Token, nil, &adminView); resp.StatusCode != http.StatusOK || adminView.CollectionMode != "merchant" {
		t.Fatalf("admin session view: %d %q", resp.StatusCode, adminView.CollectionMode)
	}

	if resp := doJSON(t, client, http.MethodPost, srv.URL+"/v2/admin/settlements/"+uuid.NewString()+"/complete", login.Token, nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("complete unknown settlement: expected 404, got %d", resp.StatusCode)
	}

	// WhatsApp webhook routes are public but self-verified.
	resp, err := client.Get(srv.URL + "/v2/webhooks/whatsapp?hub.mode=subscribe&hub.verify_token=wrong&hub.challenge=42")
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong verify token: expected 403, got %d", resp.StatusCode)
	}
	resp, err = client.Post(srv.URL+"/v2/webhooks/whatsapp", "application/json", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	want := http.StatusUnauthorized
	if cfg.Settlement.WhatsApp.AppSecret == "" {
		want = http.StatusServiceUnavailable
	}
	if resp.StatusCode != want {
		t.Fatalf("unsigned whatsapp delivery: expected %d, got %d", want, resp.StatusCode)
	}

	// Release the reservation so the wallet doesn't linger reserved in the
	// shared database.
	if err := stores.treasury.ReleaseReservation(ctx, *sess.DepositReservationID); err != nil {
		t.Fatalf("release: %v", err)
	}
}
