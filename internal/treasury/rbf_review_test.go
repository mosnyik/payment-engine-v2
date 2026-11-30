package treasury

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// --- pure ---

func TestWithinPaymentWindow_UnminedUsesFirstSeen(t *testing.T) {
	reservedAt := time.Now()
	cases := []struct {
		name string
		tx   ChainTransaction
		want bool
	}{
		{"unmined, never seen", ChainTransaction{}, false},
		{"unmined, seen after reservation", ChainTransaction{SeenAt: reservedAt.Add(time.Minute)}, true},
		{"unmined, seen an hour before", ChainTransaction{SeenAt: reservedAt.Add(-time.Hour)}, false},
		{"mined time wins over seen time", ChainTransaction{BlockTime: reservedAt.Add(-time.Hour), SeenAt: reservedAt.Add(time.Minute)}, false},
	}
	for _, tc := range cases {
		if got := withinPaymentWindow(tc.tx, reservedAt); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestBlockstreamClient_ParsesInputsAndOutspend(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/address/bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4/txs":
			w.Write([]byte(blockstreamRBFFixture))
		case "/tx/prev/outspend/0":
			w.Write([]byte(`{"spent": true, "txid": "replacer", "vin": 0, "status": {"confirmed": false}}`))
		case "/tx/prev/outspend/1":
			w.Write([]byte(`{"spent": false}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c := &blockstreamClient{apiURL: server.URL, client: server.Client()}
	ctx := context.Background()

	txs, err := c.ListIncomingTransactions(ctx, "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4")
	if err != nil {
		t.Fatalf("list transactions: %v", err)
	}
	if len(txs) != 1 || len(txs[0].Inputs) != 1 || txs[0].Inputs[0] != (TxInput{TxID: "prev", Vout: 0}) {
		t.Fatalf("expected one tx spending prev:0, got %+v", txs)
	}

	spender, spent, err := c.SpentBy(ctx, "prev", 0)
	if err != nil || !spent || spender != "replacer" {
		t.Fatalf("outspend prev:0: got %q %v %v", spender, spent, err)
	}
	spender, spent, err = c.SpentBy(ctx, "prev", 1)
	if err != nil || spent || spender != "" {
		t.Fatalf("outspend prev:1: got %q %v %v", spender, spent, err)
	}
}

// --- watcher scenarios: need TEST_DATABASE_URL ---

// fakeSpendClient is a Bitcoin chain client whose outspend answers come
// from spends ("txid:vout" -> spending txid).
type fakeSpendClient struct {
	fakeChainWatcherClient
	spends map[string]string
}

func (f *fakeSpendClient) SpentBy(ctx context.Context, txid string, vout uint32) (string, bool, error) {
	spender, ok := f.spends[fmt.Sprintf("%s:%d", txid, vout)]
	return spender, ok, nil
}

type recordingAlerter struct{ alerts []ReplacedDepositAlert }

func (a *recordingAlerter) AlertDepositReplaced(ctx context.Context, alert ReplacedDepositAlert) error {
	a.alerts = append(a.alerts, alert)
	return nil
}

func newBTCWatcher(s *Store, client chainWatcherClient) *Watcher {
	return &Watcher{
		store:            s,
		pollInterval:     time.Second,
		clients:          map[wallet.Chain]chainWatcherClient{wallet.Bitcoin: client},
		minConfirmations: map[wallet.Chain]int{wallet.Bitcoin: 1},
	}
}

// btcReservation opens a Bitcoin reservation expecting 0.001 BTC.
func btcReservation(t *testing.T) (*Store, uuid.UUID, string) {
	t.Helper()
	pool := openTestPool(t)
	s := New(pool, corridor.New(pool), Config{})
	storeWithSeed(t, s)
	_, corridorID := setupCorridor(t, pool)
	tenantID := createTestTenant(t, pool)
	id, addr := insertMatchingReservation(t, s, corridorID, tenantID, wallet.Bitcoin, "BTC", "bitcoin", decimal.New(1, -3), time.Now())
	return s, id, addr
}

func unminedBTC(id string, amount decimal.Decimal, inputs ...TxInput) ChainTransaction {
	return ChainTransaction{TxID: id, CryptoAsset: "BTC", Amount: amount, IsRBF: true, Inputs: inputs}
}

func depositRow(t *testing.T, s *Store, reservationID uuid.UUID, txRef string) (status string, replacedBy *string, replacementAmount *decimal.Decimal) {
	t.Helper()
	if err := s.pool.QueryRow(context.Background(),
		`SELECT status, replaced_by_tx, replacement_amount FROM treasury_deposits WHERE reservation_id = $1 AND tx_reference = $2`,
		reservationID, txRef,
	).Scan(&status, &replacedBy, &replacementAmount); err != nil {
		t.Fatalf("load deposit %s: %v", txRef, err)
	}
	return status, replacedBy, replacementAmount
}

func TestWatcher_ClaimsUnminedTxFirstSeenAfterReservation(t *testing.T) {
	s, resID, addr := btcReservation(t)
	tx := unminedBTC("mempool-"+uuid.NewString(), decimal.New(1, -3), TxInput{TxID: "prev-" + uuid.NewString()})
	w := newBTCWatcher(s, &fakeChainWatcherClient{tip: 100, address: addr, txs: []ChainTransaction{tx}})

	w.pollOnce(context.Background())

	if status, _, _ := depositRow(t, s, resID, tx.TxID); status != "detected" {
		t.Fatalf("expected the unmined payment to be claimed as detected, got %s", status)
	}
}

// A transaction stuck in the mempool since before this reservation (first
// seen during an earlier session on the address) must not be claimed.
func TestWatcher_IgnoresUnminedTxSeenBeforeReservation(t *testing.T) {
	s, resID, addr := btcReservation(t)
	tx := unminedBTC("stale-"+uuid.NewString(), decimal.New(1, -3))
	if _, err := s.pool.Exec(context.Background(),
		`INSERT INTO treasury_tx_sightings (crypto_network, address, tx_reference, first_seen_at) VALUES ('bitcoin', $1, $2, $3)`,
		addr, tx.TxID, time.Now().Add(-time.Hour),
	); err != nil {
		t.Fatalf("insert sighting: %v", err)
	}
	w := newBTCWatcher(s, &fakeChainWatcherClient{tip: 100, address: addr, txs: []ChainTransaction{tx}})

	w.pollOnce(context.Background())

	if refs := depositRefsFor(t, s, resID); len(refs) != 0 {
		t.Fatalf("expected no deposit for a tx first seen before the reservation, got %v", refs)
	}
}

// replaceScenario claims unmined payment A, then has the client report A
// gone and replaced by B (spending A's input). B pays the address when
// replacementToUs is true.
func replaceScenario(t *testing.T, replacementToUs bool) (s *Store, resID uuid.UUID, addr string, a, b ChainTransaction, client *fakeSpendClient, w *Watcher, alerter *recordingAlerter) {
	t.Helper()
	s, resID, addr = btcReservation(t)
	input := TxInput{TxID: "prev-" + uuid.NewString(), Vout: 1}
	a = unminedBTC("orig-"+uuid.NewString(), decimal.New(1, -3), input)
	b = unminedBTC("repl-"+uuid.NewString(), decimal.New(9, -4), input)

	client = &fakeSpendClient{fakeChainWatcherClient: fakeChainWatcherClient{tip: 100, address: addr, txs: []ChainTransaction{a}}}
	w = newBTCWatcher(s, client)
	alerter = &recordingAlerter{}
	w.SetOpsAlerter(alerter)
	ctx := context.Background()

	w.pollOnce(ctx)
	if status, _, _ := depositRow(t, s, resID, a.TxID); status != "detected" {
		t.Fatalf("setup: expected A detected, got %s", status)
	}

	client.txs = nil
	if replacementToUs {
		client.txs = []ChainTransaction{b}
	}
	client.spends = map[string]string{fmt.Sprintf("%s:%d", input.TxID, input.Vout): b.TxID}
	w.pollOnce(ctx)
	return s, resID, addr, a, b, client, w, alerter
}

func TestWatcher_ReplacedTxIsHeldForReview(t *testing.T) {
	s, resID, _, a, b, _, w, alerter := replaceScenario(t, true)

	status, replacedBy, replacementAmount := depositRow(t, s, resID, a.TxID)
	if status != "replaced" || replacedBy == nil || *replacedBy != b.TxID {
		t.Fatalf("expected A replaced by %s, got status=%s by=%v", b.TxID, status, replacedBy)
	}
	if replacementAmount == nil || !replacementAmount.Equal(b.Amount) {
		t.Fatalf("expected replacement amount %s, got %v", b.Amount, replacementAmount)
	}
	if len(alerter.alerts) != 1 || alerter.alerts[0].ReplacementTx != b.TxID {
		t.Fatalf("expected one ops alert naming %s, got %+v", b.TxID, alerter.alerts)
	}

	// Waiting on ops: the replacement is never claimed on its own.
	w.pollOnce(context.Background())
	if refs := depositRefsFor(t, s, resID); len(refs) != 1 || refs[0] != a.TxID {
		t.Fatalf("expected only A while awaiting review, got %v", refs)
	}
	if len(alerter.alerts) != 1 {
		t.Fatalf("expected the alert to fire once, got %d", len(alerter.alerts))
	}
}

func TestWatcher_ReplacementPayingElsewhereHasNoAmount(t *testing.T) {
	s, resID, _, a, _, _, _, _ := replaceScenario(t, false)
	status, _, replacementAmount := depositRow(t, s, resID, a.TxID)
	if status != "replaced" || replacementAmount != nil {
		t.Fatalf("expected replaced with no replacement amount, got status=%s amount=%v", status, replacementAmount)
	}
}

// A payment that is merely missing from the listing (explorer lag, or
// dropped without a replacement) keeps waiting.
func TestWatcher_MissingButUnreplacedTxKeepsWaiting(t *testing.T) {
	s, resID, addr := btcReservation(t)
	a := unminedBTC("slow-"+uuid.NewString(), decimal.New(1, -3), TxInput{TxID: "prev-" + uuid.NewString()})
	client := &fakeSpendClient{fakeChainWatcherClient: fakeChainWatcherClient{tip: 100, address: addr, txs: []ChainTransaction{a}}}
	w := newBTCWatcher(s, client)
	ctx := context.Background()
	w.pollOnce(ctx)

	client.txs = nil
	w.pollOnce(ctx)

	if status, _, _ := depositRow(t, s, resID, a.TxID); status != "detected" {
		t.Fatalf("expected an unreplaced missing tx to stay detected, got %s", status)
	}
}

// After rejection the address is reused by a new reservation; the
// replacement, mined later inside the new payment window, must still never
// be claimed.
func TestWatcher_ReplacementNeverClaimedByAnotherReservation(t *testing.T) {
	s, resID, addr, _, b, client, w, _ := replaceScenario(t, true)
	ctx := context.Background()
	rejectReplaced(t, s, resID)

	var tenantID, corridorID uuid.UUID
	if err := s.pool.QueryRow(ctx, `SELECT tenant_id, corridor_id FROM treasury_address_reservations WHERE id = $1`, resID).Scan(&tenantID, &corridorID); err != nil {
		t.Fatalf("load reservation: %v", err)
	}
	var res2 uuid.UUID
	if err := s.pool.QueryRow(ctx,
		`INSERT INTO treasury_address_reservations
		   (tenant_id, corridor_id, provider_name, custody_type, crypto_asset, crypto_network, address, status, reserved_at, expected_amount)
		 VALUES ($1, $2, 'self_custody_wallet', 'self_custody', 'BTC', 'bitcoin', $3, 'reserved', now(), $4)
		 RETURNING id`,
		tenantID, corridorID, addr, b.Amount,
	).Scan(&res2); err != nil {
		t.Fatalf("insert second reservation: %v", err)
	}
	releaseReservationOnCleanup(t, s, res2)

	mined := b
	mined.Confirmed, mined.BlockHeight, mined.BlockTime = true, 100, time.Now()
	client.txs = []ChainTransaction{mined}
	w.pollOnce(ctx)

	if refs := depositRefsFor(t, s, res2); len(refs) != 0 {
		t.Fatalf("expected the replacing tx never to be claimed, got %v", refs)
	}
}

func resolveReplaced(t *testing.T, s *Store, resID uuid.UUID, accept bool) error {
	t.Helper()
	ctx := context.Background()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	if err := s.ResolveReplacedDeposit(ctx, tx, resID, uuid.New(), accept, "test verdict"); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return nil
}

func rejectReplaced(t *testing.T, s *Store, resID uuid.UUID) {
	t.Helper()
	if err := resolveReplaced(t, s, resID, false); err != nil {
		t.Fatalf("reject: %v", err)
	}
}

func TestResolveReplacedDeposit_AcceptFollowsReplacement(t *testing.T) {
	s, resID, _, a, b, client, w, _ := replaceScenario(t, true)
	ctx := context.Background()
	if err := resolveReplaced(t, s, resID, true); err != nil {
		t.Fatalf("accept: %v", err)
	}

	w.pollOnce(ctx)
	if status, _, _ := depositRow(t, s, resID, b.TxID); status != "detected" {
		t.Fatalf("expected the accepted replacement to be claimed as detected, got %s", status)
	}

	mined := b
	mined.Confirmed, mined.BlockHeight, mined.BlockTime = true, 100, time.Now()
	client.txs = []ChainTransaction{mined}
	client.tip = 102 // 3 confirmations: the RBF-signaled floor
	w.pollOnce(ctx)
	if status, _, _ := depositRow(t, s, resID, b.TxID); status != "confirmed" {
		t.Fatalf("expected the replacement to confirm, got %s", status)
	}
	if status, _, _ := depositRow(t, s, resID, a.TxID); status != "replaced" {
		t.Fatalf("expected the original to stay replaced, got %s", status)
	}
	total, err := s.GetConfirmedDepositTotal(ctx, resID)
	if err != nil || !total.Equal(b.Amount) {
		t.Fatalf("expected settlement on the replacement's %s, got %s (%v)", b.Amount, total, err)
	}
}

func TestResolveReplacedDeposit_AcceptRefusedWhenReplacementPaysElsewhere(t *testing.T) {
	s, resID, _, _, _, _, _, _ := replaceScenario(t, false)
	if err := resolveReplaced(t, s, resID, true); !errors.Is(err, ErrReplacementNotToAddress) {
		t.Fatalf("expected ErrReplacementNotToAddress, got %v", err)
	}
}

func TestResolveReplacedDeposit_RejectReleasesReservation(t *testing.T) {
	s, resID, _, _, _, _, _, _ := replaceScenario(t, true)
	rejectReplaced(t, s, resID)

	var status string
	if err := s.pool.QueryRow(context.Background(), `SELECT status FROM treasury_address_reservations WHERE id = $1`, resID).Scan(&status); err != nil {
		t.Fatalf("load reservation: %v", err)
	}
	if status != "released" {
		t.Fatalf("expected the reservation released, got %s", status)
	}
	if err := resolveReplaced(t, s, resID, false); !errors.Is(err, ErrNoReplacedDeposit) {
		t.Fatalf("expected a second verdict to be refused, got %v", err)
	}
}
