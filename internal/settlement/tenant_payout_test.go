package settlement

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/session"
	"github.com/sirfi/payment-engine-v2/internal/treasury"
)

type tenantPayoutFixture struct {
	env      *testEnv
	provider *fakeSettlementProvider
	sess     *session.Session
	st       *Settlement
}

// awaitingTenantPayout drives a session collected into the tenant's own
// registered wallet through dispatch.
func awaitingTenantPayout(t *testing.T) *tenantPayoutFixture {
	t.Helper()
	f := &tenantPayoutFixture{provider: &fakeSettlementProvider{name: "tenantnever-" + uuid.NewString()[:6], enabled: true, outcome: OutcomeAccepted, ref: "never"}}
	f.env = setupTestEnv(t, f.provider)
	t.Cleanup(f.env.Cleanup)
	f.env.withWhatsApp(t) // the profit account our share is paid to

	ctx := context.Background()
	cs := f.env.settlement.corridorStore
	if _, err := cs.UpsertProviderBinding(ctx, f.env.corridorID, corridor.ProviderTypeCollection, platformTestCollectionName, 1, false, nil); err != nil {
		t.Fatalf("disable platform collection: %v", err)
	}
	if _, err := cs.UpsertProviderBinding(ctx, f.env.corridorID, corridor.ProviderTypeCollection, "tenant_provided_wallet", 1, true, nil); err != nil {
		t.Fatalf("bind tenant wallet: %v", err)
	}

	f.sess = f.env.createDepositConfirmedSessionTo(t, decimal.NewFromInt(99000), decimal.NewFromInt(100), testBankDestination)
	if f.sess.CollectionMode != treasury.CollectionModeTenant {
		t.Fatalf("expected a tenant-collected session, got %q", f.sess.CollectionMode)
	}
	row := f.env.waitForSettlementRow(t, f.sess.ID)
	f.env.dispatchSettlement(t, row.ID)
	f.st = f.env.waitForSettlementStatus(t, row.ID, StatusAwaitingTenantPayout)
	return f
}

// dispatchSettlement claims and processes this settlement specifically —
// unlike runDispatchOnce, which takes the oldest pending one in the shared
// database, whoever left it there.
func (e *testEnv) dispatchSettlement(t *testing.T, settlementID uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	st, err := scanSettlement(e.pool.QueryRow(ctx,
		`UPDATE settlements SET status = 'dispatching', updated_at = now()
		 WHERE id = $1 AND status = 'pending_dispatch' RETURNING `+settlementColumns, settlementID))
	if err != nil {
		t.Fatalf("claim settlement %s: %v", settlementID, err)
	}
	if err := e.settlement.processSettlement(ctx, st); err != nil {
		t.Fatalf("process settlement: %v", err)
	}
}

// outboxPayloads returns the payloads of eventType for sessionID, oldest first.
func outboxPayloads(t *testing.T, env *testEnv, eventType string, sessionID uuid.UUID) []map[string]string {
	t.Helper()
	rows, err := env.pool.Query(context.Background(),
		`SELECT payload FROM outbox_events WHERE event_type = $1 AND payload->>'session_id' = $2 ORDER BY created_at`,
		eventType, sessionID.String())
	if err != nil {
		t.Fatalf("query outbox: %v", err)
	}
	defer rows.Close()
	var out []map[string]string
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan outbox: %v", err)
		}
		var m map[string]string
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("decode outbox payload: %v", err)
		}
		out = append(out, m)
	}
	return out
}

type attemptRow struct {
	Provider, Status, Reference, Reason string
}

func settlementAttempts(t *testing.T, env *testEnv, settlementID uuid.UUID) []attemptRow {
	t.Helper()
	rows, err := env.pool.Query(context.Background(),
		`SELECT provider_name, status, COALESCE(provider_reference, ''), COALESCE(failure_reason, '')
		 FROM settlement_attempts WHERE settlement_id = $1 ORDER BY attempt_number`, settlementID)
	if err != nil {
		t.Fatalf("query attempts: %v", err)
	}
	defer rows.Close()
	var out []attemptRow
	for rows.Next() {
		var a attemptRow
		if err := rows.Scan(&a.Provider, &a.Status, &a.Reference, &a.Reason); err != nil {
			t.Fatalf("scan attempt: %v", err)
		}
		out = append(out, a)
	}
	return out
}

func TestTenantPayout_TenantPaysInsteadOfUs(t *testing.T) {
	f := awaitingTenantPayout(t)
	env, ctx := f.env, context.Background()

	if f.provider.calls != 0 {
		t.Fatalf("a tenant-collected session must never reach a payout provider, got %d dispatches", f.provider.calls)
	}
	if n := ledgerTxnCount(t, env, f.sess.ID); n != 0 {
		t.Fatalf("expected no ledger postings (the crypto was never ours), got %d", n)
	}
	if !f.st.TenantPayableAmount.Equal(decimal.NewFromInt(99000)) ||
		!f.st.MerchantProfitAmount.Valid || !f.st.MerchantProfitAmount.Decimal.Equal(decimal.NewFromInt(1000)) {
		t.Fatalf("expected payout 99000 and our share 1000, got %s / %+v", f.st.TenantPayableAmount, f.st.MerchantProfitAmount)
	}
	if got, _ := env.session.GetSession(ctx, f.sess.ID); got.Status != session.StatusSettling {
		t.Fatalf("expected the session settling while the tenant pays, got %s", got.Status)
	}
	var reservation string
	if err := env.pool.QueryRow(ctx, `SELECT status FROM treasury_address_reservations WHERE id = $1`, *f.sess.DepositReservationID).Scan(&reservation); err != nil || reservation != "released" {
		t.Fatalf("expected the tenant's wallet freed for its next session, got %q (%v)", reservation, err)
	}

	events := outboxPayloads(t, env, "settlement.awaiting_tenant_payout", f.sess.ID)
	if len(events) != 1 {
		t.Fatalf("expected one awaiting_tenant_payout event, got %d", len(events))
	}
	e := events[0]
	if e["tenant_id"] != env.tenantID.String() || e["payout_amount"] != "99000" || e["platform_share_amount"] != "1000" ||
		e["platform_share_account_number"] != "1234567890" || e["platform_share_bank"] != "Providus Bank" ||
		e["fiat_currency"] != env.fiat || e["report_path"] != "/v2/sessions/"+f.sess.ID.String()+"/payout" {
		t.Fatalf("unexpected awaiting_tenant_payout payload: %+v", e)
	}
}

func TestTenantPayout_ReportPaidSettlesOnce(t *testing.T) {
	f := awaitingTenantPayout(t)
	env, ctx := f.env, context.Background()

	st, err := env.settlement.ReportTenantPayout(ctx, env.tenantID, f.sess.ID, TenantPayoutReport{
		Outcome: TenantPayoutPaid, Reference: " TRF-001 ", ReportedBy: "api_key:test",
	})
	if err != nil {
		t.Fatalf("report paid: %v", err)
	}
	if st.Status != StatusSettled {
		t.Fatalf("expected settled, got %s", st.Status)
	}
	env.waitForSessionStatus(t, f.sess.ID, session.StatusSettled)
	attempts := settlementAttempts(t, env, f.st.ID)
	if len(attempts) != 1 || attempts[0] != (attemptRow{Provider: TenantProviderName, Status: "succeeded", Reference: "TRF-001"}) {
		t.Fatalf("expected one succeeded tenant attempt with the reference, got %+v", attempts)
	}
	if completed := outboxPayloads(t, env, "settlement.completed", f.sess.ID); len(completed) != 1 || completed[0]["payout_reference"] != "TRF-001" {
		t.Fatalf("expected one settlement.completed with the reference, got %+v", completed)
	}
	if n := ledgerTxnCount(t, env, f.sess.ID); n != 0 {
		t.Fatalf("expected still no ledger postings, got %d", n)
	}

	// Reported twice: refused, nothing changes.
	if _, err := env.settlement.ReportTenantPayout(ctx, env.tenantID, f.sess.ID, TenantPayoutReport{
		Outcome: TenantPayoutPaid, Reference: "TRF-002", ReportedBy: "api_key:test",
	}); !errors.Is(err, ErrNotAwaitingTenantPayout) {
		t.Fatalf("expected a second report refused, got %v", err)
	}
	if n := len(settlementAttempts(t, env, f.st.ID)); n != 1 {
		t.Fatalf("expected no extra attempt, got %d", n)
	}
}

func TestTenantPayout_ReportFailedKeepsWaiting(t *testing.T) {
	f := awaitingTenantPayout(t)
	env, ctx := f.env, context.Background()

	for _, reason := range []string{"recipient bank offline", "name mismatch"} {
		st, err := env.settlement.ReportTenantPayout(ctx, env.tenantID, f.sess.ID, TenantPayoutReport{
			Outcome: TenantPayoutFailed, Reason: reason, ReportedBy: "api_key:test",
		})
		if err != nil {
			t.Fatalf("report failed: %v", err)
		}
		if st.Status != StatusAwaitingTenantPayout {
			t.Fatalf("a failed report must keep the payout open, got %s", st.Status)
		}
	}
	failures := outboxPayloads(t, env, "settlement.tenant_payout_failed", f.sess.ID)
	if len(failures) != 2 || failures[0]["reason"] != "recipient bank offline" || failures[1]["reason"] != "name mismatch" ||
		failures[0]["settlement_id"] != f.st.ID.String() {
		t.Fatalf("expected one event per failed report, got %+v", failures)
	}
	if got, _ := env.session.GetSession(ctx, f.sess.ID); got.Status != session.StatusSettling {
		t.Fatalf("expected the session still settling, got %s", got.Status)
	}

	// The tenant pays after all.
	if _, err := env.settlement.ReportTenantPayout(ctx, env.tenantID, f.sess.ID, TenantPayoutReport{
		Outcome: TenantPayoutPaid, Reference: "TRF-RETRY", ReportedBy: "api_key:test",
	}); err != nil {
		t.Fatalf("report paid after failures: %v", err)
	}
	env.waitForSessionStatus(t, f.sess.ID, session.StatusSettled)
	attempts := settlementAttempts(t, env, f.st.ID)
	if len(attempts) != 3 || attempts[0].Status != "reported_failed" || attempts[0].Reason != "recipient bank offline" ||
		attempts[1].Status != "reported_failed" || attempts[2].Status != "succeeded" {
		t.Fatalf("expected two failed reports then the paid one, got %+v", attempts)
	}

	// Nothing more to report once settled.
	if _, err := env.settlement.ReportTenantPayout(ctx, env.tenantID, f.sess.ID, TenantPayoutReport{
		Outcome: TenantPayoutFailed, Reason: "late", ReportedBy: "api_key:test",
	}); !errors.Is(err, ErrNotAwaitingTenantPayout) {
		t.Fatalf("expected a report after settlement refused, got %v", err)
	}
}

func TestTenantPayout_ReportChecks(t *testing.T) {
	f := awaitingTenantPayout(t)
	env, ctx := f.env, context.Background()

	for name, r := range map[string]TenantPayoutReport{
		"unknown status":      {Outcome: "done", Reference: "x"},
		"paid, no reference":  {Outcome: TenantPayoutPaid},
		"reference too long":  {Outcome: TenantPayoutPaid, Reference: string(make([]byte, 256))},
		"reason too long":     {Outcome: TenantPayoutFailed, Reason: string(make([]byte, 501))},
		"empty status string": {Reference: "x"},
	} {
		if _, err := env.settlement.ReportTenantPayout(ctx, env.tenantID, f.sess.ID, r); !errors.Is(err, ErrInvalidPayoutReport) {
			t.Errorf("%s: expected ErrInvalidPayoutReport, got %v", name, err)
		}
	}

	// Another tenant's session is "not found".
	if _, err := env.settlement.ReportTenantPayout(ctx, uuid.New(), f.sess.ID, TenantPayoutReport{Outcome: TenantPayoutPaid, Reference: "x"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for another tenant, got %v", err)
	}
	if _, err := env.settlement.TenantPayout(ctx, uuid.New(), f.sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound reading another tenant's payout, got %v", err)
	}
}

// A session whose crypto is ours has no tenant payout.
func TestTenantPayout_PlatformSessionHasNone(t *testing.T) {
	provider := &fakeSettlementProvider{name: "platformpay-" + uuid.NewString()[:6], enabled: true, outcome: OutcomeAccepted, ref: "ref-" + uuid.NewString()}
	env := setupTestEnv(t, provider)
	defer env.Cleanup()
	ctx := context.Background()

	sess := env.createDepositConfirmedSession(t, decimal.NewFromInt(99000), decimal.NewFromInt(100))
	if sess.CollectionMode != treasury.CollectionModePlatform {
		t.Fatalf("expected a platform session, got %q", sess.CollectionMode)
	}
	// Dispatch it, so no pending settlement is left for another test's
	// runDispatchOnce (it claims the oldest in the shared database).
	env.dispatchSettlement(t, env.waitForSettlementRow(t, sess.ID).ID)
	if _, err := env.settlement.ReportTenantPayout(ctx, env.tenantID, sess.ID, TenantPayoutReport{Outcome: TenantPayoutPaid, Reference: "x"}); !errors.Is(err, ErrNotAwaitingTenantPayout) {
		t.Fatalf("expected ErrNotAwaitingTenantPayout, got %v", err)
	}
}

// Ops can still complete it, e.g. when the tenant paid but can't call us.
func TestTenantPayout_OpsCanComplete(t *testing.T) {
	f := awaitingTenantPayout(t)
	env, ctx := f.env, context.Background()

	st, err := env.settlement.ManualSettle(ctx, f.st.ID, "admin:test")
	if err != nil {
		t.Fatalf("manual settle: %v", err)
	}
	if st.Status != StatusSettled {
		t.Fatalf("expected settled, got %s", st.Status)
	}
	env.waitForSessionStatus(t, f.sess.ID, session.StatusSettled)
	if attempts := settlementAttempts(t, env, f.st.ID); len(attempts) != 1 || attempts[0].Provider != TenantProviderName || attempts[0].Status != "succeeded" {
		t.Fatalf("expected a tenant attempt recorded, got %+v", attempts)
	}
	if n := ledgerTxnCount(t, env, f.sess.ID); n != 0 {
		t.Fatalf("expected no ledger postings, got %d", n)
	}
	if _, err := env.settlement.ReportTenantPayout(ctx, env.tenantID, f.sess.ID, TenantPayoutReport{Outcome: TenantPayoutPaid, Reference: "x"}); !errors.Is(err, ErrNotAwaitingTenantPayout) {
		t.Fatalf("expected the tenant's report refused after ops completed it, got %v", err)
	}
}
