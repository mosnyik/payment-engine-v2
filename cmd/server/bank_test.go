package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sirfi/payment-engine-v2/internal/bank"
	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/platform/gateway"
)

// TestBanksResolve drives POST /v2/banks/resolve through the real router,
// with the sandbox resolver swapped in so Nuban is never called.
func TestBanksResolve(t *testing.T) {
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

	tenantID, err := stores.tenant.CreateTenant(ctx, "Bank Resolver "+uuid.NewString())
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	if err := stores.tenant.ApproveKYB(ctx, tenantID); err != nil {
		t.Fatalf("approve kyb: %v", err)
	}
	issue := func(perms ...string) [2]string {
		key, secret, err := stores.tenant.IssueAPIKey(ctx, tenantID, perms...)
		if err != nil {
			t.Fatalf("issue api key: %v", err)
		}
		return [2]string{key, secret}
	}
	unscoped := issue()
	sessionsOnly := issue(gateway.PermissionSessionsWrite, gateway.PermissionSessionsRead)
	banks := issue(gateway.PermissionBanksResolve)

	post := func(k [2]string, body any) (int, map[string]any, string) {
		t.Helper()
		raw, _ := json.Marshal(body)
		ts := jsonNumberString(time.Now().UnixMilli())
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v2/banks/resolve", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-API-Key", k[0])
		req.Header.Set("X-Timestamp", ts)
		req.Header.Set("X-Signature", gateway.Sign(k[1], http.MethodPost, "/v2/banks/resolve", ts, raw))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("POST /v2/banks/resolve: %v", err)
		}
		defer resp.Body.Close()
		text, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(text, &out)
		return resp.StatusCode, out, string(text)
	}
	body := func(acct string) map[string]any {
		return map[string]any{"bank_code": "058", "account_number": acct}
	}

	// No provider configured (test config has none): 503.
	if code, _, text := post(banks, body("0123456781")); code != http.StatusServiceUnavailable {
		t.Fatalf("not configured: expected 503, got %d: %s", code, text)
	}

	stores.bank = bank.New(bank.SandboxResolver{})
	router, err = buildRouter(cfg, stores)
	if err != nil {
		t.Fatalf("rebuild router: %v", err)
	}
	srv.Config.Handler = router

	// Explicit permission: unscoped and sessions-only keys are refused.
	for name, k := range map[string][2]string{"unscoped": unscoped, "sessions-only": sessionsOnly} {
		if code, _, text := post(k, body("0123456781")); code != http.StatusForbidden {
			t.Fatalf("%s key: expected 403, got %d: %s", name, code, text)
		}
	}

	code, out, text := post(banks, body("0123456781"))
	if code != http.StatusOK || out["account_name"] != "SANDBOX ACCOUNT 6781" || out["bank_code"] != "058" || out["account_number"] != "0123456781" {
		t.Fatalf("match: got %d %s", code, text)
	}
	if code, _, text := post(banks, body("0123456780")); code != http.StatusNotFound {
		t.Fatalf("not found: expected 404, got %d: %s", code, text)
	}
	if code, _, text := post(banks, body("0123456789")); code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable: expected 503, got %d: %s", code, text)
	}
	if code, _, text := post(banks, body("12345")); code != http.StatusBadRequest {
		t.Fatalf("bad format: expected 400, got %d: %s", code, text)
	}
	if code, _, text := post(banks, map[string]any{"bank_code": "058", "account_number": "0123456781", "extra": 1}); code != http.StatusBadRequest {
		t.Fatalf("unknown field: expected 400, got %d: %s", code, text)
	}
}
