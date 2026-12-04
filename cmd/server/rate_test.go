// Acceptance test for the public GET /rate/{fiatCurrency} endpoint
// (rate_handlers.go) — over the actual HTTP router, proving it's reachable
// with no auth header at all (unlike every other route except
// /admin/login and the inbound webhooks), not just that
// rate.Store.GetCurrentRate works in isolation (already covered by
// internal/rate's own tests).
package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/rate"
)

// newRateTestServer builds a fresh router against the shared dev database,
// same setup every other cmd/server acceptance test uses.
func newRateTestServer(t *testing.T) (*httptest.Server, *appStores, *db.Pool) {
	t.Helper()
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
	return srv, stores, pool
}

// seedRateCorridor creates a corridor for fiatCurrency — the endpoint only
// publishes rates for currencies with an active corridor. Returns its ID.
func seedRateCorridor(t *testing.T, stores *appStores, fiatCurrency string, active bool) uuid.UUID {
	t.Helper()
	id, err := stores.corridor.UpsertCorridor(context.Background(), corridor.UpsertCorridorInput{
		CryptoAsset: "USDT", CryptoNetwork: "TRC20", FiatCurrency: fiatCurrency, Active: active,
		TravelRuleWindow: 24 * time.Hour, ComplianceHoldTimeout: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("seed corridor %s: %v", fiatCurrency, err)
	}
	return id
}

func TestGetRate_PublicEndpointReturnsPersistedCurrentRate(t *testing.T) {
	srv, stores, pool := newRateTestServer(t)
	client := srv.Client()
	ctx := context.Background()

	// Same "TST"+random-suffix convention session_test.go/settlement_test.go
	// already use — a unique, canonically-uppercase currency per run avoids
	// colliding with data left over from a previous run against the same
	// live dev database.
	fiatCurrency := "TST" + strings.ToUpper(uuid.NewString()[:8])
	seedRateCorridor(t, stores, fiatCurrency, true)
	if err := rate.UpsertProviderRate(ctx, pool, rate.Quote{
		Provider:  rate.ProviderCoinMarketCap,
		Rate:      decimal.RequireFromString("1354.735"),
		FetchedAt: time.Now(),
	}, fiatCurrency); err != nil {
		t.Fatalf("upsert provider rate: %v", err)
	}
	// Zero spread: this test is about the pipeline and formatting, not the
	// spread (TestGetRate_AppliesConfiguredSpread covers that).
	if _, err := stores.rate.UpdateSettings(ctx, fiatCurrency, ptrDecimal(decimal.Zero), nil); err != nil {
		t.Fatalf("zero spread: %v", err)
	}
	// The endpoint reads current_rates, not provider_rates directly — seed
	// it the same way rate.CurrentRateJob's periodic tick would.
	if _, err := stores.rate.ComputeAndPersistCurrentRate(ctx, fiatCurrency); err != nil {
		t.Fatalf("compute and persist current rate: %v", err)
	}

	var got struct {
		Rate string `json:"rate"`
	}
	// No token argument at all — doJSON only sets an Authorization header
	// when one is passed, and this call passes none, proving the route
	// really is reachable unauthenticated.
	resp := doJSON(t, client, http.MethodGet, srv.URL+"/v2/rate/"+fiatCurrency, "", nil, &got)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if got.Rate != "1,354.735" {
		t.Fatalf("expected comma-grouped rate 1,354.735, got %q", got.Rate)
	}
}

func TestGetRate_SystemRateWinsWhenNoExternalProviderAvailable(t *testing.T) {
	// Proves the full pipeline end to end over HTTP: system_rates is a
	// legitimate winning input to GetBestQuote (the "ceiling" — see
	// ARCHITECTURE.md §7), not just CoinMarketCap, and CurrentRateJob's compute
	// step is what makes that selection visible to this public endpoint.
	srv, stores, _ := newRateTestServer(t)
	client := srv.Client()
	ctx := context.Background()

	fiatCurrency := "TST" + strings.ToUpper(uuid.NewString()[:8])
	seedRateCorridor(t, stores, fiatCurrency, true)
	if err := stores.rate.SetSystemRate(ctx, fiatCurrency, decimal.NewFromInt(1650), decimal.Zero, decimal.Zero); err != nil {
		t.Fatalf("set system rate: %v", err)
	}
	if _, err := stores.rate.ComputeAndPersistCurrentRate(ctx, fiatCurrency); err != nil {
		t.Fatalf("compute and persist current rate: %v", err)
	}

	var got struct {
		Rate string `json:"rate"`
	}
	resp := doJSON(t, client, http.MethodGet, srv.URL+"/v2/rate/"+fiatCurrency, "", nil, &got)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	// Default 1% spread (no rate_settings row): 1650 - 16.5.
	if got.Rate != "1,633.5" {
		t.Fatalf("expected 1,633.5 (1650 minus the default 1%% spread), got %q", got.Rate)
	}
}

func TestGetRate_CurrencyLowercaseIsNormalized(t *testing.T) {
	srv, stores, _ := newRateTestServer(t)
	client := srv.Client()
	ctx := context.Background()

	fiatCurrency := "TST" + strings.ToUpper(uuid.NewString()[:8])
	seedRateCorridor(t, stores, fiatCurrency, true)
	if err := stores.rate.SetSystemRate(ctx, fiatCurrency, decimal.NewFromInt(1650), decimal.Zero, decimal.Zero); err != nil {
		t.Fatalf("set system rate: %v", err)
	}
	if _, err := stores.rate.ComputeAndPersistCurrentRate(ctx, fiatCurrency); err != nil {
		t.Fatalf("compute and persist current rate: %v", err)
	}

	var got struct {
		Rate string `json:"rate"`
	}
	if _, err := stores.rate.UpdateSettings(ctx, fiatCurrency, ptrDecimal(decimal.Zero), nil); err != nil {
		t.Fatalf("zero spread: %v", err)
	}
	// lower-cased on the wire — real callers shouldn't have to get casing
	// exactly right (/rate/ngn should work same as /rate/NGN).
	lower := strings.ToLower(fiatCurrency)
	resp := doJSON(t, client, http.MethodGet, srv.URL+"/v2/rate/"+lower, "", nil, &got)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for a lowercase currency path segment, got %d", resp.StatusCode)
	}
	if got.Rate != "1,650" {
		t.Fatalf("expected 1,650 (whole number, no trailing decimal point), got %q", got.Rate)
	}
}

func TestGetRate_UnknownCurrencyReturns404(t *testing.T) {
	srv, _, _ := newRateTestServer(t)
	client := srv.Client()

	unseeded := "TST" + strings.ToUpper(uuid.NewString()[:8])
	resp := doJSON(t, client, http.MethodGet, srv.URL+"/v2/rate/"+unseeded, "", nil, &struct{}{})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for a currency with no data at all, got %d", resp.StatusCode)
	}
}

func TestGetRate_SetButNotYetComputedReturns404(t *testing.T) {
	// system_rates having a row is not enough on its own — the endpoint
	// reads current_rates, populated only once CurrentRateJob (or a test's
	// direct ComputeAndPersistCurrentRate call) has actually run.
	srv, stores, _ := newRateTestServer(t)
	client := srv.Client()
	ctx := context.Background()

	fiatCurrency := "TST" + strings.ToUpper(uuid.NewString()[:8])
	seedRateCorridor(t, stores, fiatCurrency, true)
	if err := stores.rate.SetSystemRate(ctx, fiatCurrency, decimal.NewFromInt(1000), decimal.Zero, decimal.Zero); err != nil {
		t.Fatalf("set system rate: %v", err)
	}

	resp := doJSON(t, client, http.MethodGet, srv.URL+"/v2/rate/"+fiatCurrency, "", nil, &struct{}{})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 (current rate not computed yet), got %d", resp.StatusCode)
	}
}

func TestGetRate_NoActiveCorridorReturns404(t *testing.T) {
	// A computed current_rates row isn't enough: once a currency's last
	// corridor is deactivated, CurrentRateJob stops refreshing it, so the
	// endpoint must stop serving that frozen value — and serve it again
	// once a corridor is reactivated.
	srv, stores, _ := newRateTestServer(t)
	client := srv.Client()
	ctx := context.Background()

	fiatCurrency := "TST" + strings.ToUpper(uuid.NewString()[:8])
	if err := stores.rate.SetSystemRate(ctx, fiatCurrency, decimal.NewFromInt(1650), decimal.Zero, decimal.Zero); err != nil {
		t.Fatalf("set system rate: %v", err)
	}
	if _, err := stores.rate.ComputeAndPersistCurrentRate(ctx, fiatCurrency); err != nil {
		t.Fatalf("compute and persist current rate: %v", err)
	}
	url := srv.URL + "/v2/rate/" + fiatCurrency

	// No corridor at all.
	if resp := doJSON(t, client, http.MethodGet, url, "", nil, &struct{}{}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("no corridor: expected 404, got %d", resp.StatusCode)
	}

	// Only an inactive corridor.
	corridorID := seedRateCorridor(t, stores, fiatCurrency, false)
	if resp := doJSON(t, client, http.MethodGet, url, "", nil, &struct{}{}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("inactive corridor: expected 404, got %d", resp.StatusCode)
	}

	// Reactivated: published again.
	if _, _, err := stores.corridor.UpdateCorridor(ctx, corridorID, func(c *corridor.Corridor) error {
		c.Active = true
		return nil
	}); err != nil {
		t.Fatalf("reactivate corridor: %v", err)
	}
	if resp := doJSON(t, client, http.MethodGet, url, "", nil, &struct{}{}); resp.StatusCode != http.StatusOK {
		t.Fatalf("reactivated corridor: expected 200, got %d", resp.StatusCode)
	}
}
