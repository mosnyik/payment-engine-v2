package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/platform/adminauth"
	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/platform/eventbus"
	"github.com/sirfi/payment-engine-v2/internal/platform/gateway"
	"github.com/sirfi/payment-engine-v2/internal/settlement"
	"github.com/sirfi/payment-engine-v2/internal/treasury"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// A session collected into the tenant's own wallet: the tenant reads what
// it owes, reports a failure, then reports it paid, over the real router.
func TestTenantPayoutOverHTTP(t *testing.T) {
	cfg := testConfig(t)
	cfg.Settlement.WhatsApp.ProfitAccountBank = "Providus Bank"
	cfg.Settlement.WhatsApp.ProfitAccountNumber = "1234567890"
	cfg.Settlement.WhatsApp.ProfitAccountName = "2Settle Ltd"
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

	newTenant := func() (uuid.UUID, func(method, path string, body []byte, out any) *http.Response) {
		tenantID, err := stores.tenant.CreateTenant(ctx, "Tenant Payout HTTP Test "+uuid.NewString())
		if err != nil {
			t.Fatalf("create tenant: %v", err)
		}
		if err := stores.tenant.ApproveKYB(ctx, tenantID); err != nil {
			t.Fatalf("approve kyb: %v", err)
		}
		apiKey, secret, err := stores.tenant.IssueAPIKey(ctx, tenantID)
		if err != nil {
			t.Fatalf("issue api key: %v", err)
		}
		return tenantID, func(method, path string, body []byte, out any) *http.Response {
			t.Helper()
			ts := jsonNumberString(time.Now().UnixMilli())
			req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(string(body)))
			req.Header.Set("X-API-Key", apiKey)
			req.Header.Set("X-Timestamp", ts)
			req.Header.Set("X-Signature", gateway.Sign(secret, method, path, ts, body))
			if body != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("%s %s: %v", method, path, err)
			}
			defer resp.Body.Close()
			if out != nil {
				if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
					t.Fatalf("decode %s %s: %v", method, path, err)
				}
			}
			return resp
		}
	}
	tenantID, doSigned := newTenant()

	fiatCurrency := "TST" + uuid.NewString()[:8]
	corridorID, err := stores.corridor.UpsertCorridor(ctx, corridor.UpsertCorridorInput{
		CryptoAsset: "USDT", CryptoNetwork: string(wallet.Ethereum), FiatCurrency: fiatCurrency,
		Active: true, TravelRuleWindow: time.Hour, ComplianceHoldTimeout: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("upsert corridor: %v", err)
	}
	if err := stores.tenant.SetCorridorEntitlement(ctx, tenantID, corridorID, true); err != nil {
		t.Fatalf("entitlement: %v", err)
	}
	if err := stores.rate.SetSystemRate(ctx, fiatCurrency, decimal.NewFromInt(1000), decimal.Zero, decimal.Zero); err != nil {
		t.Fatalf("set system rate: %v", err)
	}
	if _, err := stores.rate.ComputeAndPersistCurrentRate(ctx, fiatCurrency); err != nil {
		t.Fatalf("persist current rate: %v", err)
	}
	if err := stores.treasury.RegisterTenantCustomWallet(ctx, tenantID, wallet.Ethereum, uniqueEVMAddress(t), ""); err != nil {
		t.Fatalf("register tenant wallet: %v", err)
	}
	if _, err := stores.corridor.UpsertProviderBinding(ctx, corridorID, corridor.ProviderTypeCollection, "tenant_provided_wallet", 1, true, nil); err != nil {
		t.Fatalf("bind tenant wallet: %v", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go stores.bus.Run(runCtx, 30*time.Millisecond)
	go settlement.NewDispatchWorker(stores.settlement, 30*time.Millisecond).Run(runCtx)

	// Session -> (no screening vendor) compliance_hold -> resolved -> pending.
	sess, err := stores.session.CreateSession(ctx, tenantID, "USDT", string(wallet.Ethereum), fiatCurrency, decimal.NewFromInt(99000),
		json.RawMessage(`{"account_number":"0123456789","bank_code":"044"}`), "")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	adminID, err := adminauth.New(pool, cfg.AdminSessionTTL).CreateAdmin(ctx, "payout-test-"+uuid.NewString()+"@sirfi.test", "correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if _, err := stores.session.ResolveComplianceHold(ctx, sess.ID, adminID, true, "verified"); err != nil {
		t.Fatalf("resolve hold: %v", err)
	}
	sess, err = stores.session.GetSession(ctx, sess.ID)
	if err != nil || sess.DepositReservationID == nil || sess.CollectionMode != treasury.CollectionModeTenant {
		t.Fatalf("expected a pending tenant-mode session, got %+v (%v)", sess, err)
	}
	sessionID := sess.ID.String()
	payoutPath := "/v2/sessions/" + sessionID + "/payout"

	// Nothing to pay yet.
	if resp := doSigned(http.MethodGet, payoutPath, nil, nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("payout before deposit: expected 409, got %d", resp.StatusCode)
	}

	if _, err := pool.Exec(ctx,
		`INSERT INTO treasury_deposits (reservation_id, status, crypto_asset, crypto_network, amount, tx_reference, confirmed_at)
		 SELECT $1, 'confirmed', 'USDT', r.crypto_network, 100, $2, now() FROM treasury_address_reservations r WHERE r.id = $1`,
		*sess.DepositReservationID, "tenant-payout-http-"+uuid.NewString(),
	); err != nil {
		t.Fatalf("insert deposit: %v", err)
	}
	for _, eventType := range []string{"treasury.deposit_detected", "treasury.deposit_confirmed"} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		payload, _ := json.Marshal(map[string]string{"tx_reference": "tenant-payout-http-" + uuid.NewString()})
		if err := stores.bus.Publish(ctx, tx, eventbus.Event{
			EventType: eventType, AggregateType: "treasury_deposit", AggregateID: *sess.DepositReservationID, Payload: payload,
		}); err != nil {
			t.Fatalf("publish %s: %v", eventType, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit: %v", err)
		}
	}
	waitForHTTPStatus(t, doSigned, sessionID, "settling")

	type payoutBody struct {
		Status               string `json:"status"`
		PayoutAmount         string `json:"payout_amount"`
		PlatformShareAmount  string `json:"platform_share_amount"`
		PlatformShareAccount struct {
			Bank          string `json:"bank"`
			AccountNumber string `json:"account_number"`
		} `json:"platform_share_account"`
	}
	var got payoutBody
	if resp := doSigned(http.MethodGet, payoutPath, nil, &got); resp.StatusCode != http.StatusOK {
		t.Fatalf("get payout: expected 200, got %d", resp.StatusCode)
	}
	if got.Status != "awaiting_tenant_payout" || got.PayoutAmount != "99000" || got.PlatformShareAmount != "1000" ||
		got.PlatformShareAccount.Bank != "Providus Bank" || got.PlatformShareAccount.AccountNumber != "1234567890" {
		t.Fatalf("unexpected payout: %+v", got)
	}

	// Another tenant can't see or report it.
	_, otherSigned := newTenant()
	if resp := otherSigned(http.MethodGet, payoutPath, nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("other tenant get: expected 404, got %d", resp.StatusCode)
	}
	if resp := otherSigned(http.MethodPost, payoutPath, []byte(`{"status":"paid","reference":"x"}`), nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("other tenant report: expected 404, got %d", resp.StatusCode)
	}

	// Bad reports.
	for _, body := range []string{`{"status":"paid"}`, `{"status":"done","reference":"x"}`, `not json`} {
		if resp := doSigned(http.MethodPost, payoutPath, []byte(body), nil); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("report %s: expected 400, got %d", body, resp.StatusCode)
		}
	}

	// Failed: recorded, still waiting.
	if resp := doSigned(http.MethodPost, payoutPath, []byte(`{"status":"failed","reason":"bank offline"}`), &got); resp.StatusCode != http.StatusOK || got.Status != "awaiting_tenant_payout" {
		t.Fatalf("report failed: expected 200 still awaiting, got %d %+v", resp.StatusCode, got)
	}

	// Paid: settled, and only once.
	if resp := doSigned(http.MethodPost, payoutPath, []byte(`{"status":"paid","reference":"TRF-HTTP-1"}`), &got); resp.StatusCode != http.StatusOK || got.Status != "settled" {
		t.Fatalf("report paid: expected 200 settled, got %d %+v", resp.StatusCode, got)
	}
	waitForHTTPStatus(t, doSigned, sessionID, "settled")
	var conflict struct {
		Code string `json:"code"`
	}
	if resp := doSigned(http.MethodPost, payoutPath, []byte(`{"status":"paid","reference":"TRF-HTTP-2"}`), &conflict); resp.StatusCode != http.StatusConflict || conflict.Code != "no_tenant_payout_waiting" {
		t.Fatalf("second report: expected 409 no_tenant_payout_waiting, got %d %+v", resp.StatusCode, conflict)
	}
}
