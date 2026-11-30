package treasury

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// --- pure rules: no database needed ---

func TestCheckAmountMatch(t *testing.T) {
	expected := decimal.RequireFromString("100")
	cases := []struct {
		amount string
		want   amountMatch
	}{
		{"100", amountExact},
		{"100.5", amountOverpaid},
		{"98", amountWithinTolerance}, // exactly 2% under
		{"99.9", amountWithinTolerance},
		{"97.99", amountUnderpaid},
		{"50", amountUnderpaid},
	}
	for _, tc := range cases {
		if got := checkAmountMatch(decimal.RequireFromString(tc.amount), expected); got != tc.want {
			t.Errorf("checkAmountMatch(%s, 100) = %v, want %v", tc.amount, got, tc.want)
		}
	}
}

func TestWithinPaymentWindow(t *testing.T) {
	reservedAt := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		blockTime time.Time
		want      bool
	}{
		{"mined after reservation", reservedAt.Add(time.Minute), true},
		{"mined inside clock-skew allowance", reservedAt.Add(-90 * time.Second), true},
		{"mined exactly at skew edge", reservedAt.Add(-paymentWindowSkew), true},
		{"mined before the window (earlier session's payment)", reservedAt.Add(-10 * time.Minute), false},
		{"unmined", time.Time{}, false},
	}
	for _, tc := range cases {
		if got := withinPaymentWindow(ChainTransaction{BlockTime: tc.blockTime}, reservedAt); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRankDepositCandidates(t *testing.T) {
	base := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	tx := func(id, amount string, minute int) ChainTransaction {
		return ChainTransaction{TxID: id, Amount: decimal.RequireFromString(amount), BlockTime: base.Add(time.Duration(minute) * time.Minute)}
	}
	ids := func(txs []ChainTransaction) []string {
		out := make([]string, len(txs))
		for i, t := range txs {
			out[i] = t.TxID
		}
		return out
	}
	expected := decimal.RequireFromString("22.94275")

	t.Run("acceptable before underpaid even when underpaid is earlier", func(t *testing.T) {
		got := ids(rankDepositCandidates([]ChainTransaction{
			tx("under", "21.79669", 1),
			tx("exact", "22.94275", 5),
		}, &expected))
		if got[0] != "exact" {
			t.Fatalf("want exact first, got %v", got)
		}
	})

	t.Run("closest acceptable amount wins", func(t *testing.T) {
		got := ids(rankDepositCandidates([]ChainTransaction{
			tx("over-far", "30", 1),
			tx("over-near", "23", 2),
			tx("tolerance", "22.9", 3),
		}, &expected))
		if got[0] != "tolerance" || got[1] != "over-near" || got[2] != "over-far" {
			t.Fatalf("want [tolerance over-near over-far], got %v", got)
		}
	})

	t.Run("equal amounts: earliest wins", func(t *testing.T) {
		got := ids(rankDepositCandidates([]ChainTransaction{
			tx("later", "22.94275", 9),
			tx("earlier", "22.94275", 2),
		}, &expected))
		if got[0] != "earlier" {
			t.Fatalf("want earlier first, got %v", got)
		}
	})

	t.Run("underpaid only: closest underpaid wins", func(t *testing.T) {
		got := ids(rankDepositCandidates([]ChainTransaction{
			tx("far", "10", 1),
			tx("near", "20", 2),
		}, &expected))
		if got[0] != "near" {
			t.Fatalf("want near first, got %v", got)
		}
	})

	t.Run("no expected amount: earliest wins", func(t *testing.T) {
		got := ids(rankDepositCandidates([]ChainTransaction{
			tx("b", "5", 3),
			tx("a", "500", 1),
		}, nil))
		if got[0] != "a" {
			t.Fatalf("want a first, got %v", got)
		}
	})
}

// --- watcher scenarios: need TEST_DATABASE_URL ---

// insertMatchingReservation creates an open self-custody reservation with
// an expected amount and a chosen reserved_at, released on cleanup.
func insertMatchingReservation(t *testing.T, s *Store, corridorID, tenantID uuid.UUID, chain wallet.Chain, asset, network string, expected decimal.Decimal, reservedAt time.Time) (uuid.UUID, string) {
	t.Helper()
	ctx := context.Background()
	addr, err := s.allocateOrReuseAddress(ctx, tenantID, chain)
	if err != nil {
		t.Fatalf("allocate address: %v", err)
	}
	var id uuid.UUID
	if err := s.pool.QueryRow(ctx,
		`INSERT INTO treasury_address_reservations
		   (tenant_id, corridor_id, provider_name, custody_type, crypto_asset, crypto_network, address, status, reserved_at, expected_amount)
		 VALUES ($1, $2, 'self_custody_wallet', 'self_custody', $3, $4, $5, 'reserved', $6, $7)
		 RETURNING id`,
		tenantID, corridorID, asset, network, addr, reservedAt, expected,
	).Scan(&id); err != nil {
		t.Fatalf("insert reservation: %v", err)
	}
	releaseReservationOnCleanup(t, s, id)
	return id, addr
}

func depositRefsFor(t *testing.T, s *Store, reservationID uuid.UUID) []string {
	t.Helper()
	rows, err := s.pool.Query(context.Background(),
		`SELECT tx_reference FROM treasury_deposits WHERE reservation_id = $1 ORDER BY created_at`, reservationID)
	if err != nil {
		t.Fatalf("list deposits: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			t.Fatalf("scan deposit: %v", err)
		}
		out = append(out, ref)
	}
	return out
}

func newMatchingWatcher(s *Store, client chainWatcherClient) *Watcher {
	return &Watcher{
		store:            s,
		pollInterval:     time.Second,
		clients:          map[wallet.Chain]chainWatcherClient{wallet.Tron: client},
		minConfirmations: map[wallet.Chain]int{wallet.Tron: 1},
	}
}

// The v1 incident: the address was reused, and the new session (expecting
// 22.94275) settled on the previous session's 21.79669 tx. A tx mined
// before the reservation existed must never be matched.
func TestWatcher_IgnoresTxMinedBeforeReservation(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	_, corridorID := setupCorridor(t, pool)
	tenantID := createTestTenant(t, pool)

	reservedAt := time.Now()
	resID, addr := insertMatchingReservation(t, s, corridorID, tenantID, wallet.Tron, "USDT", "trc20", decimal.RequireFromString("22.94275"), reservedAt)

	oldTx := ChainTransaction{TxID: "old-" + uuid.NewString(), CryptoAsset: "USDT", Amount: decimal.RequireFromString("21.79669"), Confirmed: true, BlockTime: reservedAt.Add(-time.Hour)}
	client := &fakeChainWatcherClient{tip: 100, address: addr, txs: []ChainTransaction{oldTx}}
	w := newMatchingWatcher(s, client)
	w.pollOnce(ctx)

	if refs := depositRefsFor(t, s, resID); len(refs) != 0 {
		t.Fatalf("expected no deposit from a tx mined before the reservation, got %v", refs)
	}

	newTx := ChainTransaction{TxID: "new-" + uuid.NewString(), CryptoAsset: "USDT", Amount: decimal.RequireFromString("22.94275"), Confirmed: true, BlockTime: reservedAt.Add(time.Minute)}
	client.txs = []ChainTransaction{oldTx, newTx}
	w.pollOnce(ctx)

	refs := depositRefsFor(t, s, resID)
	if len(refs) != 1 || refs[0] != newTx.TxID {
		t.Fatalf("expected only the in-window tx %s, got %v", newTx.TxID, refs)
	}
}

// One tx can never settle two reservations, even if the explorer reports
// it at both (or two reservations are open on the same address over time).
func TestWatcher_OneTxClaimedByOneReservation(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	_, corridorID := setupCorridor(t, pool)
	tenantID := createTestTenant(t, pool)

	reservedAt := time.Now().Add(-time.Minute)
	expected := decimal.RequireFromString("10")
	resA, addrA := insertMatchingReservation(t, s, corridorID, tenantID, wallet.Tron, "USDT", "trc20", expected, reservedAt)
	resB, addrB := insertMatchingReservation(t, s, corridorID, tenantID, wallet.Tron, "USDT", "trc20", expected, reservedAt)

	shared := ChainTransaction{TxID: "shared-" + uuid.NewString(), CryptoAsset: "USDT", Amount: expected, Confirmed: true, BlockTime: time.Now()}
	client := &fakeChainWatcherClient{tip: 100, byAddress: map[string][]ChainTransaction{
		addrA: {shared},
		addrB: {shared},
	}}
	w := newMatchingWatcher(s, client)
	w.pollOnce(ctx)
	w.pollOnce(ctx)

	a, b := depositRefsFor(t, s, resA), depositRefsFor(t, s, resB)
	if len(a)+len(b) != 1 {
		t.Fatalf("expected the shared tx on exactly one reservation, got A=%v B=%v", a, b)
	}
}

// With several in-window txs, the one matching the expected amount wins
// over an earlier underpaid one.
func TestWatcher_PicksBestRankedTx(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	_, corridorID := setupCorridor(t, pool)
	tenantID := createTestTenant(t, pool)

	reservedAt := time.Now().Add(-10 * time.Minute)
	resID, addr := insertMatchingReservation(t, s, corridorID, tenantID, wallet.Tron, "USDT", "trc20", decimal.RequireFromString("22.94275"), reservedAt)

	under := ChainTransaction{TxID: "under-" + uuid.NewString(), CryptoAsset: "USDT", Amount: decimal.RequireFromString("21.79669"), Confirmed: true, BlockTime: reservedAt.Add(time.Minute)}
	exact := ChainTransaction{TxID: "exact-" + uuid.NewString(), CryptoAsset: "USDT", Amount: decimal.RequireFromString("22.94275"), Confirmed: true, BlockTime: reservedAt.Add(5 * time.Minute)}
	w := newMatchingWatcher(s, &fakeChainWatcherClient{tip: 100, address: addr, txs: []ChainTransaction{under, exact}})
	w.pollOnce(ctx)

	refs := depositRefsFor(t, s, resID)
	if len(refs) != 1 || refs[0] != exact.TxID {
		t.Fatalf("expected only %s, got %v", exact.TxID, refs)
	}
	total, err := s.GetConfirmedDepositTotal(ctx, resID)
	if err != nil {
		t.Fatalf("confirmed total: %v", err)
	}
	if !total.Equal(exact.Amount) {
		t.Fatalf("expected settlement amount %s, got %s", exact.Amount, total)
	}
}

// Once matched, a reservation never switches to (or adds) another tx — not
// even a better one, and not while its own tx is missing from a lagging
// index. Underpaid stays underpaid: settlement sees only that tx's amount.
func TestWatcher_NeverSwitchesMatchedTx(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	_, corridorID := setupCorridor(t, pool)
	tenantID := createTestTenant(t, pool)

	reservedAt := time.Now().Add(-10 * time.Minute)
	resID, addr := insertMatchingReservation(t, s, corridorID, tenantID, wallet.Tron, "USDT", "trc20", decimal.RequireFromString("50"), reservedAt)

	// First seen: an underpaid tx, not yet confirmed (tip below its height).
	first := ChainTransaction{TxID: "first-" + uuid.NewString(), CryptoAsset: "USDT", Amount: decimal.RequireFromString("40"), Confirmed: false, BlockTime: reservedAt.Add(time.Minute)}
	client := &fakeChainWatcherClient{tip: 100, address: addr, txs: []ChainTransaction{first}}
	w := newMatchingWatcher(s, client)
	w.pollOnce(ctx)

	// Index lags: first is missing, and a better tx appears.
	better := ChainTransaction{TxID: "better-" + uuid.NewString(), CryptoAsset: "USDT", Amount: decimal.RequireFromString("50"), Confirmed: true, BlockTime: reservedAt.Add(2 * time.Minute)}
	client.txs = []ChainTransaction{better}
	w.pollOnce(ctx)

	refs := depositRefsFor(t, s, resID)
	if len(refs) != 1 || refs[0] != first.TxID {
		t.Fatalf("expected the reservation to keep only %s, got %v", first.TxID, refs)
	}

	// first reappears confirmed: it is the one that confirms.
	first.Confirmed = true
	client.txs = []ChainTransaction{better, first}
	w.pollOnce(ctx)

	total, err := s.GetConfirmedDepositTotal(ctx, resID)
	if err != nil {
		t.Fatalf("confirmed total: %v", err)
	}
	if !total.Equal(first.Amount) {
		t.Fatalf("expected settlement on the underpaid tx's %s, got %s", first.Amount, total)
	}
}
