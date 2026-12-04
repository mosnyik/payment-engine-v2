package treasury

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

func TestIsStableAsset(t *testing.T) {
	cases := map[string]bool{
		"USDT":       true,
		"usdt":       true,
		"USDT-TRC20": true,
		"BTC":        false,
		"ETH":        false,
		"BNB":        false,
		"TRX":        false,
	}
	for asset, want := range cases {
		if got := isStableAsset(asset); got != want {
			t.Fatalf("isStableAsset(%q) = %v, want %v", asset, got, want)
		}
	}
}

// insertTestReservation inserts a self-custody reservation row directly
// (below ReserveAddress) so sweep bookkeeping tests don't need a real
// wallet seed or provider wiring.
func insertTestReservation(t *testing.T, pool *db.Pool, corridorID uuid.UUID, chain wallet.Chain, asset, address string) uuid.UUID {
	t.Helper()
	return insertReservationFor(t, pool, createTestTenant(t, pool), corridorID, chain, asset, address)
}

func insertReservationFor(t *testing.T, pool *db.Pool, tenantID, corridorID uuid.UUID, chain wallet.Chain, asset, address string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(context.Background(),
		`INSERT INTO treasury_address_reservations
		   (tenant_id, corridor_id, provider_name, custody_type, crypto_asset, crypto_network, address, status)
		 VALUES ($1, $2, 'self_custody_wallet', 'self_custody', $3, $4, $5, 'reserved')
		 RETURNING id`,
		tenantID, corridorID, asset, string(chain), address,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert reservation: %v", err)
	}
	s := &Store{pool: pool}
	releaseReservationOnCleanup(t, s, id)
	return id
}

// insertConfirmedDeposit records a confirmed deposit of the reservation's
// own asset.
func insertConfirmedDeposit(t *testing.T, s *Store, reservationID uuid.UUID, txReference string, amount decimal.Decimal, confirmedAt time.Time) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := s.pool.QueryRow(context.Background(),
		`INSERT INTO treasury_deposits (reservation_id, status, crypto_asset, crypto_network, amount, tx_reference, confirmed_at)
		 SELECT $1, 'confirmed', r.crypto_asset, r.crypto_network, $2, $3, $4 FROM treasury_address_reservations r WHERE r.id = $1
		 RETURNING id`,
		// Suffixed so reruns never collide on the one-tx-one-reservation
		// unique key (crypto_network, tx_reference).
		reservationID, amount, txReference+"-"+uuid.NewString(), confirmedAt,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert confirmed deposit: %v", err)
	}
	return id
}

// hdReservation reserves (directly) one of a fresh tenant's real HD
// addresses, so the sweep can derive its key and destination.
func hdReservation(t *testing.T, s *Store, chain wallet.Chain, asset string) (uuid.UUID, string) {
	t.Helper()
	ctx := context.Background()
	tenantID := createTestTenant(t, s.pool)
	_, corridorID := setupCorridor(t, s.pool)
	address, err := s.allocateOrReuseAddress(ctx, tenantID, chain)
	if err != nil {
		t.Fatalf("allocate hd address: %v", err)
	}
	return insertReservationFor(t, s.pool, tenantID, corridorID, chain, asset, address), address
}

// fakeSweepChain is a sweepChain whose sends and transaction states the
// test scripts.
type fakeSweepChain struct {
	mu       sync.Mutex
	outcomes []fakeSweepOutcome // consumed in order; the last one repeats
	states   map[string]sweepTxState
	calls    int
	delay    time.Duration
	lastReq  sweepRequest
}

type fakeSweepOutcome struct {
	out sweepOutcome
	err error
}

func (f *fakeSweepChain) sweep(_ context.Context, req sweepRequest) (sweepOutcome, error) {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastReq = req
	i := min(f.calls, len(f.outcomes)-1)
	f.calls++
	o := f.outcomes[i]
	if o.out.TxHash != "" {
		o.out.TxHash = fmt.Sprintf("%s-%d", o.out.TxHash, f.calls)
	}
	return o.out, o.err
}

func (f *fakeSweepChain) txState(_ context.Context, txHash string) (sweepTxState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.states[txHash]; ok {
		return st, nil
	}
	return txPending, nil
}

func (f *fakeSweepChain) setState(txHash string, st sweepTxState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.states == nil {
		f.states = map[string]sweepTxState{}
	}
	f.states[txHash] = st
}

type recordingSweepAlerter struct {
	mu     sync.Mutex
	alerts []SweepAlert
}

func (r *recordingSweepAlerter) AlertSweep(_ context.Context, a SweepAlert) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.alerts = append(r.alerts, a)
	return nil
}

func newTestSweeper(s *Store, chain wallet.Chain, fake *fakeSweepChain, cfg SweepConfig) (*Sweeper, *recordingSweepAlerter) {
	sw := NewSweeper(s, cfg, nil, nil, nil)
	sw.chains[chain] = fake
	alerts := &recordingSweepAlerter{}
	sw.SetAlerter(alerts)
	return sw, alerts
}

type sweepRow struct {
	ID           uuid.UUID
	Status       string
	Attempt      int
	TxHash       string
	GasTxHash    string
	GasWalletLow bool
	Amount       decimal.Decimal
	Destination  string
}

func sweepRows(t *testing.T, pool *db.Pool, reservationID uuid.UUID) []sweepRow {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT id, status, attempt, COALESCE(tx_hash, ''), COALESCE(gas_tx_hash, ''), gas_wallet_low, amount, destination_address
		 FROM treasury_sweeps WHERE reservation_id = $1 ORDER BY created_at, id`, reservationID)
	if err != nil {
		t.Fatalf("query sweeps: %v", err)
	}
	defer rows.Close()
	var out []sweepRow
	for rows.Next() {
		var r sweepRow
		if err := rows.Scan(&r.ID, &r.Status, &r.Attempt, &r.TxHash, &r.GasTxHash, &r.GasWalletLow, &r.Amount, &r.Destination); err != nil {
			t.Fatalf("scan sweep: %v", err)
		}
		out = append(out, r)
	}
	return out
}

// depositSweepState returns a deposit's sweep link and whether it's swept.
func depositSweepState(t *testing.T, pool *db.Pool, depositID uuid.UUID) (*uuid.UUID, bool) {
	t.Helper()
	var sweepID *uuid.UUID
	var swept bool
	if err := pool.QueryRow(context.Background(),
		`SELECT sweep_id, swept_at IS NOT NULL FROM treasury_deposits WHERE id = $1`, depositID).Scan(&sweepID, &swept); err != nil {
		t.Fatalf("query deposit: %v", err)
	}
	return sweepID, swept
}

func openSweepFor(t *testing.T, s *Store, reservationID uuid.UUID) openSweep {
	t.Helper()
	open, err := s.listOpenSweeps(context.Background())
	if err != nil {
		t.Fatalf("list open sweeps: %v", err)
	}
	for _, sw := range open {
		if sw.ReservationID == reservationID {
			return sw
		}
	}
	t.Fatalf("no open sweep for reservation %s", reservationID)
	return openSweep{}
}

func TestSweepFeeArithmetic(t *testing.T) {
	// Bitcoin: 10.5 + 68 per input + 43 for the output, rounded up.
	if got := btcSweepVSize(1); got != 122 {
		t.Fatalf("vsize(1) = %d, want 122", got)
	}
	if got := btcSweepFee(2, 10); got != 1900 {
		t.Fatalf("fee(2 inputs, 10 sat/vB) = %d, want 1900", got)
	}
	if got := btcSweepFee(1, 0.2); got != 122 {
		t.Fatalf("fee below the relay minimum = %d, want 122 (1 sat/vB)", got)
	}

	// EVM native: balance minus 21000 x gas price.
	gwei20 := decimal.New(20, 9).BigInt()
	amount, ok := evmNativeSweepAmount(decimal.New(1, 18).BigInt(), gwei20)
	if !ok || amount.String() != "999580000000000000" {
		t.Fatalf("evm amount = %v (%v), want 999580000000000000", amount, ok)
	}
	if _, ok := evmNativeSweepAmount(decimal.New(84, 13).BigInt(), gwei20); ok {
		t.Fatalf("a balance of exactly twice the fee should not be swept")
	}

	// Tron: free bandwidth -> no fee; none -> 0.3 TRX; new destination -> +1.1 TRX.
	cases := []struct {
		balance, bandwidth int64
		destExists         bool
		want               int64
		ok                 bool
	}{
		{5_000_000, 600, true, 5_000_000, true},
		{5_000_000, 0, true, 4_700_000, true},
		{5_000_000, 600, false, 3_900_000, true},
		{5_000_000, 0, false, 3_600_000, true},
		{500_000, 0, true, 0, false},
		{0, 600, true, 0, false},
	}
	for _, c := range cases {
		got, ok := tronNativeSweepAmount(c.balance, c.bandwidth, c.destExists)
		if got != c.want || ok != c.ok {
			t.Fatalf("tron(%d, bw %d, dest %v) = %d %v, want %d %v", c.balance, c.bandwidth, c.destExists, got, ok, c.want, c.ok)
		}
	}
}

func TestGetSweepableDeposits_SumsUnswept(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	_, corridorID := setupCorridor(t, pool)
	reservationID := insertTestReservation(t, pool, corridorID, wallet.Ethereum, "USDT", "addr-"+uniqueAsset(t))
	ctx := context.Background()

	insertConfirmedDeposit(t, s, reservationID, "tx-1", decimal.NewFromInt(100), time.Now())
	insertConfirmedDeposit(t, s, reservationID, "tx-2", decimal.NewFromInt(50), time.Now())

	deposits, total, err := s.getSweepableDeposits(ctx, reservationID)
	if err != nil {
		t.Fatalf("get sweepable deposits: %v", err)
	}
	if len(deposits) != 2 {
		t.Fatalf("expected 2 deposits, got %d", len(deposits))
	}
	if !total.Equal(decimal.NewFromInt(150)) {
		t.Fatalf("expected total 150, got %s", total)
	}
}

func TestListSweepCandidates(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	_, corridorID := setupCorridor(t, pool)
	ctx := context.Background()
	res := func(name, asset string) uuid.UUID {
		return insertTestReservation(t, pool, corridorID, wallet.Ethereum, asset, "addr-"+name+"-"+uniqueAsset(t))
	}
	addSweep := func(reservationID uuid.UUID, status string, gasLow bool, age string) {
		t.Helper()
		if _, err := pool.Exec(ctx,
			`INSERT INTO treasury_sweeps (reservation_id, crypto_asset, amount, destination_address, status, gas_wallet_low, created_at, updated_at)
			 VALUES ($1, 'ETH', 1, 'x', $2, $3, now() - $4::interval, now() - $4::interval)`,
			reservationID, status, gasLow, age); err != nil {
			t.Fatalf("insert sweep: %v", err)
		}
	}

	volatile := res("volatile", "ETH")
	insertConfirmedDeposit(t, s, volatile, "tx-volatile", decimal.NewFromInt(1), time.Now())

	aboveThreshold := res("above", "USDT")
	insertConfirmedDeposit(t, s, aboveThreshold, "tx-above", decimal.NewFromInt(2000), time.Now())

	oldButSmall := res("old", "USDT")
	insertConfirmedDeposit(t, s, oldButSmall, "tx-old", decimal.NewFromInt(10), time.Now().Add(-48*time.Hour))

	notYet := res("notyet", "USDT")
	insertConfirmedDeposit(t, s, notYet, "tx-notyet", decimal.NewFromInt(10), time.Now())

	withOpen := res("open", "ETH")
	insertConfirmedDeposit(t, s, withOpen, "tx-open", decimal.NewFromInt(1), time.Now())
	addSweep(withOpen, "broadcast", false, "0 seconds")

	justFailed := res("justfailed", "ETH")
	insertConfirmedDeposit(t, s, justFailed, "tx-justfailed", decimal.NewFromInt(1), time.Now())
	addSweep(justFailed, "failed", false, "0 seconds")

	usedUp := res("usedup", "ETH")
	insertConfirmedDeposit(t, s, usedUp, "tx-usedup", decimal.NewFromInt(1), time.Now())
	gasLowOnly := res("gaslow", "ETH")
	insertConfirmedDeposit(t, s, gasLowOnly, "tx-gaslow", decimal.NewFromInt(1), time.Now())
	for i := 0; i < 2; i++ {
		addSweep(usedUp, "failed", false, "1 hour")
		addSweep(gasLowOnly, "failed", true, "1 hour")
	}

	candidates, err := s.listSweepCandidates(ctx, decimal.NewFromInt(1000), 24*time.Hour, 2, 10*time.Minute)
	if err != nil {
		t.Fatalf("list candidates: %v", err)
	}
	cases := map[string]struct {
		id   uuid.UUID
		want bool
	}{
		"volatile (due at once)":                    {volatile, true},
		"stable above the threshold":                {aboveThreshold, true},
		"stable past the time backstop":             {oldButSmall, true},
		"stable, small and recent":                  {notYet, false},
		"a sweep already open":                      {withOpen, false},
		"failed within the retry delay":             {justFailed, false},
		"attempts used up":                          {usedUp, false},
		"gas-wallet failures don't use up attempts": {gasLowOnly, true},
	}
	for name, c := range cases {
		if got := containsID(candidates, c.id); got != c.want {
			t.Errorf("%s: candidate = %v, want %v", name, got, c.want)
		}
	}
}

func TestExecuteSweep_NoSweepableDepositsIsNoOp(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	_, corridorID := setupCorridor(t, pool)
	reservationID := insertTestReservation(t, pool, corridorID, wallet.Ethereum, "ETH", "addr-noop-"+uniqueAsset(t))

	sweeper := NewSweeper(s, SweepConfig{}, nil, nil, nil)
	if err := sweeper.ExecuteSweep(context.Background(), reservationID); err != nil {
		t.Fatalf("expected no-op (nil error) when nothing to sweep, got %v", err)
	}
}

// A reservation whose address we never derived has no key and no sweep
// destination: the sweep refuses rather than signing with a wrong key.
func TestExecuteSweep_RefusesAddressWeDidNotDerive(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	_, corridorID := setupCorridor(t, pool)
	address := "addr-unknown-" + uniqueAsset(t)
	reservationID := insertTestReservation(t, pool, corridorID, wallet.Ethereum, "ETH", address)
	insertConfirmedDeposit(t, s, reservationID, "tx-unknown", decimal.NewFromInt(100), time.Now())

	sweeper := NewSweeper(s, SweepConfig{}, nil, nil, nil)
	err := sweeper.ExecuteSweep(context.Background(), reservationID)
	if err == nil || !strings.Contains(err.Error(), "not an address we derived") {
		t.Fatalf("expected the sweep to refuse an address we never derived, got %v", err)
	}
	if rows := sweepRows(t, pool, reservationID); len(rows) != 0 {
		t.Fatalf("expected no sweep row, got %+v", rows)
	}
}

// The deposit counts as swept only once the sweep transaction confirms.
func TestSweep_DepositsMarkedSweptOnlyOnConfirmation(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	reservationID, address := hdReservation(t, s, wallet.Ethereum, "ETH")
	depositID := insertConfirmedDeposit(t, s, reservationID, "tx-confirm", decimal.NewFromInt(1), time.Now())

	fake := &fakeSweepChain{outcomes: []fakeSweepOutcome{{out: sweepOutcome{TxHash: "0xsweep", Amount: decimal.RequireFromString("0.99958")}}}}
	sweeper, _ := newTestSweeper(s, wallet.Ethereum, fake, SweepConfig{})

	if err := sweeper.ExecuteSweep(ctx, reservationID); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	platform, _ := s.GetPlatformHDWallet()
	if fake.lastReq.Address != address || fake.lastReq.Destination != platform.MainAddresses[wallet.Ethereum] || fake.lastReq.GasKey == nil {
		t.Fatalf("unexpected sweep request: %+v", fake.lastReq)
	}
	if got, _ := wallet.DeriveAddressFromKey(fake.lastReq.Key, wallet.Ethereum); got != address {
		t.Fatalf("sweep signs with the key of %s, want %s", got, address)
	}

	rows := sweepRows(t, pool, reservationID)
	if len(rows) != 1 || rows[0].Status != "broadcast" || rows[0].TxHash != "0xsweep-1" || !rows[0].Amount.Equal(decimal.RequireFromString("0.99958")) {
		t.Fatalf("expected one broadcast sweep of the sent amount, got %+v", rows)
	}
	if link, swept := depositSweepState(t, pool, depositID); link == nil || *link != rows[0].ID || swept {
		t.Fatalf("broadcast: expected the deposit linked to the sweep but not swept, got link=%v swept=%v", link, swept)
	}

	// Still pending on-chain: nothing changes.
	if err := sweeper.follow(ctx, openSweepFor(t, s, reservationID)); err != nil {
		t.Fatalf("follow pending: %v", err)
	}
	if _, swept := depositSweepState(t, pool, depositID); swept {
		t.Fatalf("deposit marked swept while the sweep is still pending")
	}

	fake.setState("0xsweep-1", txConfirmed)
	if err := sweeper.follow(ctx, openSweepFor(t, s, reservationID)); err != nil {
		t.Fatalf("follow confirmed: %v", err)
	}
	if rows := sweepRows(t, pool, reservationID); rows[0].Status != "confirmed" {
		t.Fatalf("expected the sweep confirmed, got %s", rows[0].Status)
	}
	if _, swept := depositSweepState(t, pool, depositID); !swept {
		t.Fatalf("expected the deposit swept once the sweep confirmed")
	}
	// Nothing left to sweep.
	if err := sweeper.ExecuteSweep(ctx, reservationID); err != nil || fake.calls != 1 {
		t.Fatalf("expected no second sweep, got calls=%d err=%v", fake.calls, err)
	}
}

func TestSweep_OneOpenSweepPerReservation(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	reservationID, _ := hdReservation(t, s, wallet.Ethereum, "ETH")
	insertConfirmedDeposit(t, s, reservationID, "tx-once", decimal.NewFromInt(1), time.Now())

	fake := &fakeSweepChain{delay: 50 * time.Millisecond, outcomes: []fakeSweepOutcome{{out: sweepOutcome{TxHash: "0xonce", Amount: decimal.NewFromInt(1)}}}}
	sweeper, _ := newTestSweeper(s, wallet.Ethereum, fake, SweepConfig{})

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := sweeper.ExecuteSweep(context.Background(), reservationID); err != nil {
				t.Errorf("sweep: %v", err)
			}
		}()
	}
	wg.Wait()

	if fake.calls != 1 {
		t.Fatalf("expected exactly one send, got %d", fake.calls)
	}
	if rows := sweepRows(t, pool, reservationID); len(rows) != 1 {
		t.Fatalf("expected exactly one sweep row, got %+v", rows)
	}
}

// A failed sweep returns its deposits, is retried, and pages ops once the
// last attempt fails; after that nothing retries.
func TestSweep_FailureRetriedThenGivesUp(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	reservationID, address := hdReservation(t, s, wallet.Ethereum, "ETH")
	depositID := insertConfirmedDeposit(t, s, reservationID, "tx-retry", decimal.NewFromInt(1), time.Now())

	fake := &fakeSweepChain{outcomes: []fakeSweepOutcome{{err: errors.New("node said no")}}}
	sweeper, alerts := newTestSweeper(s, wallet.Ethereum, fake, SweepConfig{MaxAttempts: 2, RetryDelay: time.Nanosecond})

	if err := sweeper.ExecuteSweep(ctx, reservationID); err == nil || !strings.Contains(err.Error(), "attempt 1/2") {
		t.Fatalf("expected attempt 1 to fail, got %v", err)
	}
	if link, swept := depositSweepState(t, pool, depositID); link != nil || swept {
		t.Fatalf("a failed sweep must return its deposits (link=%v swept=%v)", link, swept)
	}
	if len(alerts.alerts) != 0 {
		t.Fatalf("no page before the last attempt, got %+v", alerts.alerts)
	}

	candidates, err := s.listSweepCandidates(ctx, decimal.NewFromInt(1000), time.Hour, 2, time.Nanosecond)
	if err != nil {
		t.Fatalf("list candidates: %v", err)
	}
	if !containsID(candidates, reservationID) {
		t.Fatalf("expected the failed sweep to be retried")
	}

	if err := sweeper.ExecuteSweep(ctx, reservationID); err == nil || !strings.Contains(err.Error(), "attempt 2/2") {
		t.Fatalf("expected attempt 2 to fail, got %v", err)
	}
	if len(alerts.alerts) != 1 || alerts.alerts[0].Kind != SweepAlertGaveUp || alerts.alerts[0].Address != address ||
		alerts.alerts[0].Attempt != 2 || !strings.Contains(alerts.alerts[0].Error, "node said no") {
		t.Fatalf("expected one give-up page, got %+v", alerts.alerts)
	}

	if err := sweeper.ExecuteSweep(ctx, reservationID); err != nil {
		t.Fatalf("after giving up: %v", err)
	}
	if fake.calls != 2 || len(sweepRows(t, pool, reservationID)) != 2 {
		t.Fatalf("expected no third attempt, got calls=%d", fake.calls)
	}
	candidates, _ = s.listSweepCandidates(ctx, decimal.NewFromInt(1000), time.Hour, 2, time.Nanosecond)
	if containsID(candidates, reservationID) {
		t.Fatalf("a given-up sweep must not be a candidate")
	}
}

func TestSweep_FailedOnChainIsRetried(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	reservationID, _ := hdReservation(t, s, wallet.Ethereum, "ETH")
	depositID := insertConfirmedDeposit(t, s, reservationID, "tx-reverted", decimal.NewFromInt(1), time.Now())

	fake := &fakeSweepChain{outcomes: []fakeSweepOutcome{{out: sweepOutcome{TxHash: "0xrev", Amount: decimal.NewFromInt(1)}}}}
	sweeper, _ := newTestSweeper(s, wallet.Ethereum, fake, SweepConfig{})
	if err := sweeper.ExecuteSweep(ctx, reservationID); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	fake.setState("0xrev-1", txFailed)
	if err := sweeper.follow(ctx, openSweepFor(t, s, reservationID)); err == nil {
		t.Fatalf("expected the on-chain failure reported")
	}
	rows := sweepRows(t, pool, reservationID)
	if len(rows) != 1 || rows[0].Status != "failed" {
		t.Fatalf("expected the sweep failed, got %+v", rows)
	}
	if link, swept := depositSweepState(t, pool, depositID); link != nil || swept {
		t.Fatalf("expected the deposit back to unswept (link=%v swept=%v)", link, swept)
	}
}

// A token sweep short of gas tops the address up first and goes out once
// the top-up confirms.
func TestSweep_GasTopUpThenTokenSweep(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	reservationID, _ := hdReservation(t, s, wallet.Ethereum, "USDT")
	depositID := insertConfirmedDeposit(t, s, reservationID, "tx-usdt", decimal.NewFromInt(2000), time.Now())

	fake := &fakeSweepChain{outcomes: []fakeSweepOutcome{
		{out: sweepOutcome{GasTxHash: "0xgas", GasAmount: decimal.RequireFromString("0.005")}},
		{out: sweepOutcome{TxHash: "0xtoken", Amount: decimal.NewFromInt(2000)}},
	}}
	sweeper, _ := newTestSweeper(s, wallet.Ethereum, fake, SweepConfig{})

	if err := sweeper.ExecuteSweep(ctx, reservationID); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	rows := sweepRows(t, pool, reservationID)
	if len(rows) != 1 || rows[0].Status != "awaiting_gas" || rows[0].GasTxHash != "0xgas" {
		t.Fatalf("expected the sweep awaiting gas, got %+v", rows)
	}
	// The top-up is recorded, so a later native sweep of the address
	// doesn't take what's left of it for a late payment.
	var gasAmount decimal.Decimal
	if err := pool.QueryRow(ctx, `SELECT gas_top_up_amount FROM treasury_sweeps WHERE id = $1`, rows[0].ID).Scan(&gasAmount); err != nil ||
		!gasAmount.Equal(decimal.RequireFromString("0.005")) {
		t.Fatalf("expected the 0.005 top-up recorded, got %s (%v)", gasAmount, err)
	}

	// Top-up not confirmed yet: wait.
	if err := sweeper.follow(ctx, openSweepFor(t, s, reservationID)); err != nil || fake.calls != 1 {
		t.Fatalf("expected to wait for the top-up, got calls=%d err=%v", fake.calls, err)
	}

	fake.setState("0xgas", txConfirmed)
	if err := sweeper.follow(ctx, openSweepFor(t, s, reservationID)); err != nil {
		t.Fatalf("follow after top-up: %v", err)
	}
	rows = sweepRows(t, pool, reservationID)
	if len(rows) != 1 || rows[0].Status != "broadcast" || rows[0].TxHash != "0xtoken-2" || rows[0].Attempt != 1 {
		t.Fatalf("expected the same sweep sent after the top-up, got %+v", rows)
	}
	if link, _ := depositSweepState(t, pool, depositID); link == nil || *link != rows[0].ID {
		t.Fatalf("expected the deposit still linked to the sweep")
	}
}

// An empty gas wallet pages ops once and doesn't use up attempts.
func TestSweep_GasWalletLowPagesOnceAndKeepsAttempts(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	reservationID, _ := hdReservation(t, s, wallet.Ethereum, "USDT")
	insertConfirmedDeposit(t, s, reservationID, "tx-gaslow", decimal.NewFromInt(2000), time.Now())

	fake := &fakeSweepChain{outcomes: []fakeSweepOutcome{{err: fmt.Errorf("%w: ethereum 0xgas holds 0", errGasWalletLow)}}}
	sweeper, alerts := newTestSweeper(s, wallet.Ethereum, fake, SweepConfig{MaxAttempts: 2, RetryDelay: time.Nanosecond})

	for i := 0; i < 3; i++ {
		if err := sweeper.ExecuteSweep(ctx, reservationID); !errors.Is(err, errGasWalletLow) {
			t.Fatalf("round %d: expected the gas-wallet error, got %v", i, err)
		}
	}
	if fake.calls != 3 {
		t.Fatalf("expected the sweep to keep retrying past MaxAttempts, got %d calls", fake.calls)
	}
	if len(alerts.alerts) != 1 || alerts.alerts[0].Kind != SweepAlertGasWalletLow {
		t.Fatalf("expected one gas-wallet page, got %+v", alerts.alerts)
	}
	for _, r := range sweepRows(t, pool, reservationID) {
		if r.Attempt != 1 || !r.GasWalletLow {
			t.Fatalf("expected every gas-low failure to stay attempt 1, got %+v", r)
		}
	}
}

// A token the sweeper can't move is never swept as the native coin.
func TestSweep_UnsupportedAssetFailsWithoutSending(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	reservationID, _ := hdReservation(t, s, wallet.Ethereum, "USDC")
	depositID := insertConfirmedDeposit(t, s, reservationID, "tx-usdc", decimal.NewFromInt(10), time.Now())

	fake := &fakeSweepChain{outcomes: []fakeSweepOutcome{{out: sweepOutcome{TxHash: "0xwrong", Amount: decimal.NewFromInt(1)}}}}
	sweeper, alerts := newTestSweeper(s, wallet.Ethereum, fake, SweepConfig{MaxAttempts: 1})
	if err := sweeper.ExecuteSweep(context.Background(), reservationID); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("expected an unsupported-asset failure, got %v", err)
	}
	if fake.calls != 0 {
		t.Fatalf("nothing may be sent for an unsupported asset")
	}
	if link, swept := depositSweepState(t, pool, depositID); link != nil || swept {
		t.Fatalf("the deposit must stay unswept")
	}
	if len(alerts.alerts) != 1 || alerts.alerts[0].Kind != SweepAlertGaveUp {
		t.Fatalf("expected ops paged, got %+v", alerts.alerts)
	}
	for chain, cases := range map[wallet.Chain]map[string]bool{
		wallet.Bitcoin:  {"BTC": true, "USDT": false},
		wallet.Ethereum: {"ETH": true, "usdt": true, "USDC": false, "BNB": false},
		wallet.BSC:      {"BNB": true, "USDT": true, "ETH": false},
		wallet.Tron:     {"TRX": true, "USDT": true},
	} {
		for asset, want := range cases {
			if got := sweepableAsset(chain, asset); got != want {
				t.Errorf("sweepableAsset(%s, %s) = %v, want %v", chain, asset, got, want)
			}
		}
	}
}

// A sweep left 'pending' by a stopped process is failed and retried.
func TestFailStaleSweeps(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	_, corridorID := setupCorridor(t, pool)
	ctx := context.Background()
	reservationID := insertTestReservation(t, pool, corridorID, wallet.Ethereum, "ETH", "addr-stale-"+uniqueAsset(t))
	depositID := insertConfirmedDeposit(t, s, reservationID, "tx-stale", decimal.NewFromInt(1), time.Now())

	sw, claimed, err := s.claimSweep(ctx, reservationID, wallet.Ethereum, "ETH", decimal.NewFromInt(1), "0xdest", 1)
	if err != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	if _, claimed, _ := s.claimSweep(ctx, reservationID, wallet.Ethereum, "ETH", decimal.NewFromInt(1), "0xdest", 1); claimed {
		t.Fatalf("a second open sweep of one reservation must not be claimable")
	}
	if _, err := pool.Exec(ctx, `UPDATE treasury_sweeps SET updated_at = now() - interval '1 hour' WHERE id = $1`, sw.ID); err != nil {
		t.Fatalf("age sweep: %v", err)
	}
	if _, err := s.failStaleSweeps(ctx, sweepStaleAfter); err != nil {
		t.Fatalf("fail stale: %v", err)
	}
	rows := sweepRows(t, pool, reservationID)
	if len(rows) != 1 || rows[0].Status != "failed" {
		t.Fatalf("expected the stale sweep failed, got %+v", rows)
	}
	if link, _ := depositSweepState(t, pool, depositID); link != nil {
		t.Fatalf("expected the deposit released for the retry")
	}
}

// An HD address isn't handed to a new session while it still holds a
// previous session's unswept money.
func TestAllocateOrReuseAddress_WaitsForSweep(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	tenantID := createTestTenant(t, pool)
	_, corridorID := setupCorridor(t, pool)

	addr, err := s.allocateOrReuseAddress(ctx, tenantID, wallet.Ethereum)
	if err != nil {
		t.Fatalf("allocate: %v", err)
	}
	reservationID := insertReservationFor(t, pool, tenantID, corridorID, wallet.Ethereum, "ETH", addr)
	depositID := insertConfirmedDeposit(t, s, reservationID, "tx-reuse", decimal.NewFromInt(1), time.Now())
	if err := s.ReleaseReservation(ctx, reservationID); err != nil {
		t.Fatalf("release: %v", err)
	}

	next, err := s.allocateOrReuseAddress(ctx, tenantID, wallet.Ethereum)
	if err != nil {
		t.Fatalf("allocate while unswept: %v", err)
	}
	if next == addr {
		t.Fatalf("an address with an unswept deposit was reused")
	}

	if _, err := pool.Exec(ctx, `UPDATE treasury_deposits SET swept_at = now() WHERE id = $1`, depositID); err != nil {
		t.Fatalf("mark swept: %v", err)
	}
	again, err := s.allocateOrReuseAddress(ctx, tenantID, wallet.Ethereum)
	if err != nil {
		t.Fatalf("allocate after sweep: %v", err)
	}
	if again != addr {
		t.Fatalf("expected the swept address %s to be reused, got %s", addr, again)
	}
}

func containsID(ids []uuid.UUID, id uuid.UUID) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}
