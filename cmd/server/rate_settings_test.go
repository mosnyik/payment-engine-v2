package main

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/rate"
)

func ptrDecimal(d decimal.Decimal) *decimal.Decimal { return &d }

type rateSettingsBody struct {
	FiatCurrency  string   `json:"fiat_currency"`
	SpreadPercent string   `json:"spread_percent"`
	AlertEmails   []string `json:"alert_emails"`
	IsDefault     bool     `json:"is_default"`
	UpdatedAt     *string  `json:"updated_at"`
}

func TestRateSettings_AdminCRUD(t *testing.T) {
	env := newCorridorAdminTestEnv(t)
	fiat := "TST" + strings.ToUpper(uuid.NewString()[:8])
	url := env.srv.URL + "/v2/admin/rates/" + strings.ToLower(fiat) + "/settings"

	// Never saved: defaults.
	var got rateSettingsBody
	if resp := doJSON(t, env.client, http.MethodGet, url, env.token, nil, &got); resp.StatusCode != http.StatusOK {
		t.Fatalf("get defaults: expected 200, got %d", resp.StatusCode)
	}
	if !got.IsDefault || got.SpreadPercent != "1" || len(got.AlertEmails) != 0 || got.FiatCurrency != fiat {
		t.Fatalf("unexpected defaults: %+v", got)
	}

	// Set both fields.
	resp := doJSON(t, env.client, http.MethodPatch, url, env.token, map[string]any{
		"spread_percent": "2.5",
		"alert_emails":   []string{" Ops@Example.com ", "ops@example.com", "finance@example.com"},
	}, &got)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("patch: expected 200, got %d", resp.StatusCode)
	}
	if got.IsDefault || got.SpreadPercent != "2.5" || strings.Join(got.AlertEmails, ",") != "ops@example.com,finance@example.com" {
		t.Fatalf("unexpected settings after patch: %+v", got)
	}

	// Partial update keeps the other field; a JSON number works too.
	if resp := doJSON(t, env.client, http.MethodPatch, url, env.token, map[string]any{"spread_percent": 0.75}, &got); resp.StatusCode != http.StatusOK {
		t.Fatalf("partial patch: expected 200, got %d", resp.StatusCode)
	}
	if got.SpreadPercent != "0.75" || len(got.AlertEmails) != 2 {
		t.Fatalf("partial patch should keep alert_emails: %+v", got)
	}

	// Shows up in the list.
	var all []rateSettingsBody
	if resp := doJSON(t, env.client, http.MethodGet, env.srv.URL+"/v2/admin/rates/settings", env.token, nil, &all); resp.StatusCode != http.StatusOK {
		t.Fatalf("list: expected 200, got %d", resp.StatusCode)
	}
	found := false
	for _, s := range all {
		found = found || s.FiatCurrency == fiat
	}
	if !found {
		t.Fatalf("expected %s in settings list", fiat)
	}

	// Validation.
	for name, body := range map[string]map[string]any{
		"negative spread":   {"spread_percent": "-1"},
		"spread of 100":     {"spread_percent": "100"},
		"too many decimals": {"spread_percent": "1.23456"},
		"bad email":         {"alert_emails": []string{"not-an-email"}},
		"display-name form": {"alert_emails": []string{"Ops <ops@example.com>"}},
		"no fields":         {},
	} {
		if resp := doJSON(t, env.client, http.MethodPatch, url, env.token, body, &struct{}{}); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", name, resp.StatusCode)
		}
	}

	// Admin-only.
	if resp := doJSON(t, env.client, http.MethodGet, url, "", nil, &struct{}{}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: expected 401, got %d", resp.StatusCode)
	}
}

func TestGetRate_AppliesConfiguredSpread(t *testing.T) {
	env := newCorridorAdminTestEnv(t)
	ctx := context.Background()
	fiat := "TST" + strings.ToUpper(uuid.NewString()[:8])
	seedRateCorridor(t, env.stores, fiat, true)
	if err := env.stores.rate.SetSystemRate(ctx, fiat, decimal.NewFromInt(1650), decimal.Zero, decimal.Zero); err != nil {
		t.Fatalf("set system rate: %v", err)
	}
	if _, err := env.stores.rate.ComputeAndPersistCurrentRate(ctx, fiat); err != nil {
		t.Fatalf("compute current rate: %v", err)
	}

	resp := doJSON(t, env.client, http.MethodPatch, env.srv.URL+"/v2/admin/rates/"+fiat+"/settings", env.token,
		map[string]any{"spread_percent": "2.5"}, &struct{}{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("set spread: expected 200, got %d", resp.StatusCode)
	}

	// 1650 - 2.5% = 1608.75, quoted publicly...
	var got struct {
		Rate string `json:"rate"`
	}
	if resp := doJSON(t, env.client, http.MethodGet, env.srv.URL+"/v2/rate/"+fiat, "", nil, &got); resp.StatusCode != http.StatusOK {
		t.Fatalf("get rate: expected 200, got %d", resp.StatusCode)
	}
	if got.Rate != "1,608.75" {
		t.Fatalf("expected 1,608.75 after a 2.5%% spread, got %q", got.Rate)
	}

	// ...and exactly what a lock gets, with the spread recorded on it.
	lock, err := env.stores.rate.LockRate(ctx, "USDT", fiat, rate.DefaultLockTTL)
	if err != nil {
		t.Fatalf("lock rate: %v", err)
	}
	if !lock.Rate.Equal(decimal.RequireFromString("1608.75")) {
		t.Fatalf("expected lock rate 1608.75, got %s", lock.Rate)
	}
	stored, err := env.stores.rate.GetLock(ctx, lock.ID)
	if err != nil {
		t.Fatalf("get lock: %v", err)
	}
	if !stored.Rate.Equal(lock.Rate) || !stored.SpreadPercent.Valid || !stored.SpreadPercent.Decimal.Equal(decimal.RequireFromString("2.5")) {
		t.Fatalf("stored lock mismatch: rate %s spread %+v", stored.Rate, stored.SpreadPercent)
	}
}
