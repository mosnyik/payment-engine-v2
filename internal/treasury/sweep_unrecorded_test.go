package treasury

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

func TestUnrecordedAmount(t *testing.T) {
	d := decimal.RequireFromString
	floor := d("0.0001")
	cases := []struct {
		name                         string
		balance, recorded, allowance string
		want                         string // "" = nothing reported
	}{
		{"late payment", "1.5", "1", "0", "0.5"},
		{"balance matches the deposits", "1", "1", "0", ""},
		{"balance below the deposits", "0.9", "1", "0", ""},
		{"rounding dust", "1.00005", "1", "0", ""},
		{"leftover gas only", "1.004", "1", "0.005", ""},
		{"late payment on top of leftover gas", "1.505", "1", "0.005", "0.5"},
	}
	for _, c := range cases {
		got := unrecordedAmount(d(c.balance), d(c.recorded), d(c.allowance), floor)
		switch {
		case c.want == "" && got != nil:
			t.Errorf("%s: expected nothing reported, got %s", c.name, got)
		case c.want != "" && (got == nil || !got.Equal(d(c.want))):
			t.Errorf("%s: expected %s, got %v", c.name, c.want, got)
		}
	}
}

// insertReleasedReservation records an earlier, finished reservation of
// address (another session that used it before).
func insertReleasedReservation(t *testing.T, pool *db.Pool, like uuid.UUID, network, asset string, expected *decimal.Decimal) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO treasury_address_reservations
		   (tenant_id, corridor_id, provider_name, custody_type, crypto_asset, crypto_network, address, status, released_at, expected_amount)
		 SELECT tenant_id, corridor_id, provider_name, custody_type, $2, $3, address, 'released', now(), $4
		 FROM treasury_address_reservations WHERE id = $1
		 RETURNING id`,
		like, asset, network, expected,
	).Scan(&id); err != nil {
		t.Fatalf("insert released reservation: %v", err)
	}
	return id
}

// insertExpiredSession records a session that expired on reservationID.
func insertExpiredSession(t *testing.T, pool *db.Pool, reservationID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO sessions (tenant_id, corridor_id, status, fiat_currency, fiat_amount, crypto_asset, crypto_network, deposit_reservation_id)
		 SELECT tenant_id, corridor_id, 'expired', 'NGN', 1000, crypto_asset, crypto_network, id
		 FROM treasury_address_reservations WHERE id = $1
		 RETURNING id`,
		reservationID,
	).Scan(&id); err != nil {
		t.Fatalf("insert expired session: %v", err)
	}
	return id
}

func sweepUnrecorded(t *testing.T, pool *db.Pool, sweepID uuid.UUID) *decimal.Decimal {
	t.Helper()
	var v *decimal.Decimal
	if err := pool.QueryRow(context.Background(),
		`SELECT unrecorded_amount FROM treasury_sweeps WHERE id = $1`, sweepID).Scan(&v); err != nil {
		t.Fatalf("query unrecorded amount: %v", err)
	}
	return v
}

// A payment sent to an HD address after its session expired is swept with
// the next session's deposit, and ops are paged once — when that sweep
// confirms — with the expired session as the likely owner.
func TestSweep_LatePaymentPagedOnceOnConfirmation(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	reservationID, address := hdReservation(t, s, wallet.Ethereum, "ETH")
	insertConfirmedDeposit(t, s, reservationID, "tx-current", decimal.NewFromInt(1), time.Now())

	expected := decimal.RequireFromString("0.5")
	earlier := insertReleasedReservation(t, pool, reservationID, "ethereum", "ETH", &expected)
	expiredSession := insertExpiredSession(t, pool, earlier)

	// The address holds the current deposit plus the late 0.5 ETH.
	fake := &fakeSweepChain{outcomes: []fakeSweepOutcome{{out: sweepOutcome{
		TxHash: "0xlate", Amount: decimal.RequireFromString("1.49958"), Balance: decimal.RequireFromString("1.5"),
	}}}}
	sweeper, alerts := newTestSweeper(s, wallet.Ethereum, fake, SweepConfig{})

	if err := sweeper.ExecuteSweep(ctx, reservationID); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	rows := sweepRows(t, pool, reservationID)
	if len(rows) != 1 || rows[0].Status != "broadcast" {
		t.Fatalf("expected one broadcast sweep, got %+v", rows)
	}
	if got := sweepUnrecorded(t, pool, rows[0].ID); got == nil || !got.Equal(expected) {
		t.Fatalf("expected 0.5 unrecorded saved on the sweep, got %v", got)
	}
	if len(alerts.alerts) != 0 {
		t.Fatalf("no page before the sweep confirms, got %+v", alerts.alerts)
	}

	fake.setState("0xlate-1", txConfirmed)
	sw := openSweepFor(t, s, reservationID)
	if err := sweeper.follow(ctx, sw); err != nil {
		t.Fatalf("follow confirmed: %v", err)
	}
	if len(alerts.alerts) != 1 {
		t.Fatalf("expected one page, got %+v", alerts.alerts)
	}
	a := alerts.alerts[0]
	if a.Kind != SweepAlertUnrecordedFunds || !a.Amount.Equal(expected) || a.Address != address || a.TxHash != "0xlate-1" || a.CryptoAsset != "ETH" {
		t.Fatalf("unexpected page: %+v", a)
	}
	if len(a.ExpiredSessions) != 1 || a.ExpiredSessions[0].SessionID != expiredSession ||
		a.ExpiredSessions[0].ExpectedAmount == nil || !a.ExpiredSessions[0].ExpectedAmount.Equal(expected) {
		t.Fatalf("expected the expired session listed as the likely owner, got %+v", a.ExpiredSessions)
	}

	// The sweep is closed: seeing its confirmation again pages nobody.
	if err := sweeper.follow(ctx, sw); err != nil {
		t.Fatalf("follow again: %v", err)
	}
	if len(alerts.alerts) != 1 {
		t.Fatalf("expected the page sent once, got %d", len(alerts.alerts))
	}
}

// A balance made only of what we recorded (confirmed deposits, plus one
// still confirming on the open reservation) is not reported.
func TestSweep_NoPageWhenBalanceMatchesRecordedDeposits(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	reservationID, _ := hdReservation(t, s, wallet.Ethereum, "ETH")
	insertConfirmedDeposit(t, s, reservationID, "tx-match", decimal.NewFromInt(1), time.Now())
	if _, err := pool.Exec(ctx,
		`INSERT INTO treasury_deposits (reservation_id, status, crypto_asset, crypto_network, amount, tx_reference)
		 VALUES ($1, 'detected', 'ETH', 'ethereum', 0.2, $2)`,
		reservationID, "tx-confirming-"+uuid.NewString()); err != nil {
		t.Fatalf("insert detected deposit: %v", err)
	}

	fake := &fakeSweepChain{outcomes: []fakeSweepOutcome{{out: sweepOutcome{
		TxHash: "0xmatch", Amount: decimal.RequireFromString("1.19958"), Balance: decimal.RequireFromString("1.2"),
	}}}}
	sweeper, alerts := newTestSweeper(s, wallet.Ethereum, fake, SweepConfig{})
	if err := sweeper.ExecuteSweep(ctx, reservationID); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	rows := sweepRows(t, pool, reservationID)
	if got := sweepUnrecorded(t, pool, rows[0].ID); got != nil {
		t.Fatalf("expected nothing unrecorded, got %s", got)
	}
	fake.setState("0xmatch-1", txConfirmed)
	if err := sweeper.follow(ctx, openSweepFor(t, s, reservationID)); err != nil {
		t.Fatalf("follow: %v", err)
	}
	if len(alerts.alerts) != 0 {
		t.Fatalf("expected no page, got %+v", alerts.alerts)
	}
}

func TestUnrecordedFunds_AllowsGasAndOtherChains(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	ctx := context.Background()
	d := decimal.RequireFromString

	// Native coin: an earlier USDT sweep of this address left gas on it.
	ethRes, address := hdReservation(t, s, wallet.Ethereum, "ETH")
	insertConfirmedDeposit(t, s, ethRes, "tx-eth", d("1"), time.Now())
	usdtRes := insertReleasedReservation(t, pool, ethRes, "ethereum", "USDT", nil)
	if _, err := pool.Exec(ctx,
		`INSERT INTO treasury_sweeps (reservation_id, chain, crypto_asset, amount, destination_address, status, gas_tx_hash, gas_top_up_amount)
		 VALUES ($1, 'ethereum', 'USDT', 100, 'x', 'confirmed', '0xgas', 0.005)`, usdtRes); err != nil {
		t.Fatalf("insert token sweep: %v", err)
	}
	thisSweep := uuid.New()
	if got, err := s.unrecordedFunds(ctx, thisSweep, wallet.Ethereum, "ETH", address, d("1.004")); err != nil || got != nil {
		t.Fatalf("leftover gas must not count as a late payment, got %v (%v)", got, err)
	}
	if got, err := s.unrecordedFunds(ctx, thisSweep, wallet.Ethereum, "ETH", address, d("1.505")); err != nil || got == nil || !got.Equal(d("0.5")) {
		t.Fatalf("expected 0.5 beyond deposits and gas, got %v (%v)", got, err)
	}
	// Once a native sweep of the address has confirmed, that gas was taken
	// with it and no longer counts.
	if _, err := pool.Exec(ctx,
		`INSERT INTO treasury_sweeps (reservation_id, chain, crypto_asset, amount, destination_address, status, created_at)
		 VALUES ($1, 'ethereum', 'ETH', 0.004, 'x', 'confirmed', now() + interval '1 second')`, usdtRes); err != nil {
		t.Fatalf("insert native sweep: %v", err)
	}
	if got, err := s.unrecordedFunds(ctx, thisSweep, wallet.Ethereum, "ETH", address, d("1.004")); err != nil || got == nil || !got.Equal(d("0.004")) {
		t.Fatalf("expected the gas allowance gone after a native sweep, got %v (%v)", got, err)
	}

	// Tokens: deposits on the same address on another chain (ETH and BSC
	// share addresses) are not this chain's.
	tokRes, tokAddress := hdReservation(t, s, wallet.Ethereum, "USDT")
	insertConfirmedDeposit(t, s, tokRes, "tx-usdt", d("100"), time.Now())
	bscRes := insertReleasedReservation(t, pool, tokRes, "bsc", "USDT", nil)
	insertConfirmedDeposit(t, s, bscRes, "tx-bsc", d("50"), time.Now())
	if got, err := s.unrecordedFunds(ctx, uuid.New(), wallet.Ethereum, "USDT", tokAddress, d("150")); err != nil || got == nil || !got.Equal(d("50")) {
		t.Fatalf("expected 50 USDT unrecorded on ethereum, got %v (%v)", got, err)
	}
	// A deposit seen only as its session expired (reservation released, never
	// confirmed) is late too.
	if _, err := pool.Exec(ctx,
		`INSERT INTO treasury_deposits (reservation_id, status, crypto_asset, crypto_network, amount, tx_reference)
		 VALUES ($1, 'detected', 'USDT', 'ethereum', 20, $2)`,
		insertReleasedReservation(t, pool, tokRes, "ethereum", "USDT", nil), "tx-raced-"+uuid.NewString()); err != nil {
		t.Fatalf("insert raced deposit: %v", err)
	}
	if got, err := s.unrecordedFunds(ctx, uuid.New(), wallet.Ethereum, "USDT", tokAddress, d("120")); err != nil || got == nil || !got.Equal(d("20")) {
		t.Fatalf("expected the deposit on a released reservation reported, got %v (%v)", got, err)
	}
}

// The watcher only checks reserved addresses: a released one is dropped.
func TestListOpenWatchableReservations_SkipsReleased(t *testing.T) {
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	_, corridorID := setupCorridor(t, pool)
	ctx := context.Background()
	reservationID := insertTestReservation(t, pool, corridorID, wallet.Ethereum, "ETH", "addr-watch-"+uniqueAsset(t))

	listed := func() bool {
		open, err := s.listOpenWatchableReservations(ctx, 0)
		if err != nil {
			t.Fatalf("list watchable: %v", err)
		}
		for _, r := range open {
			if r.ID == reservationID {
				return true
			}
		}
		return false
	}
	if !listed() {
		t.Fatalf("expected the reserved address watched")
	}
	if err := s.ReleaseReservation(ctx, reservationID); err != nil {
		t.Fatalf("release: %v", err)
	}
	if listed() {
		t.Fatalf("expected the released address no longer watched")
	}
}
