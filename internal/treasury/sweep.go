package treasury

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// The sweeper moves funds out of our HD deposit addresses: an address of a
// tenant-supplied parent to that parent's main address, everything else to
// the platform's (see hd_parent.go sweepDestination). It runs in the
// deposit-watcher container (cmd/watcher, SWEEPER_ENABLED).
//
// Each sweep is a treasury_sweeps row that moves through
//
//	pending -> broadcast -> confirmed
//	pending -> awaiting_gas -> broadcast -> confirmed   (token sweeps short of gas)
//	any open state -> failed                             (retried, see below)
//
// and at most one sweep of a reservation is open at a time (a partial unique
// index). The deposits a sweep covers are linked to it when it starts and
// marked swept only once its transaction has confirmed on-chain; a failed
// sweep unlinks them again so the next attempt picks them up.
//
// What a sweep sends is the address's on-chain balance of the asset, less
// the network fee for native coins (v1's rule) — see sweep_chains.go.
//
// Volatile assets (BTC/ETH/BNB/TRX) sweep as soon as a deposit confirms (the
// watcher wakes the sweeper); stable ones (USDT) are batched until the
// address holds SWEEP_STABLE_BALANCE_THRESHOLD or its oldest unswept deposit
// is SWEEP_STABLE_TIME_BACKSTOP old. A failed sweep is retried after
// SWEEP_RETRY_DELAY, up to SWEEP_MAX_ATTEMPTS attempts; then ops are paged
// and it is left alone. A gas-funding wallet too low to top an address up
// pages ops but doesn't use up attempts — the sweep goes through once the
// wallet is funded.
//
// Unrecorded funds: an expired session's address is no longer watched, so a
// payment sent after expiry is never recorded as a deposit. A sweep takes
// the whole balance anyway; when that balance is more than the recorded,
// unswept deposits on the address (and, for a native coin, more than the gas
// we topped it up with for earlier token sweeps), the difference is saved on
// the sweep and ops are paged once it confirms, with the address's recently
// expired sessions as the likely owners.

// isStableAsset classifies USDT variants as "stable" for sweep batching.
func isStableAsset(cryptoAsset string) bool {
	return strings.HasPrefix(strings.ToUpper(cryptoAsset), "USDT")
}

// nativeAsset is each chain's own coin.
var nativeAsset = map[wallet.Chain]string{
	wallet.Bitcoin:  "BTC",
	wallet.Ethereum: "ETH",
	wallet.BSC:      "BNB",
	wallet.Tron:     "TRX",
}

// sweepableAsset: the sweeper moves a chain's native coin and USDT (BTC has
// no tokens); anything else at our addresses needs a person.
func sweepableAsset(chain wallet.Chain, asset string) bool {
	if strings.EqualFold(asset, nativeAsset[chain]) {
		return true
	}
	return chain != wallet.Bitcoin && isStableAsset(asset)
}

const (
	defaultSweepMaxAttempts = 5
	defaultSweepRetryDelay  = 10 * time.Minute
	// sweepDropAfter: a sent transaction the chain still doesn't know after
	// this long is treated as dropped, and the sweep as failed.
	sweepDropAfter = time.Hour
	// sweepStaleAfter: a sweep still 'pending' (claimed, never recorded as
	// sent) this long was interrupted — the process stopped mid-sweep. It's
	// failed and retried; the retry is balance-based, so funds that did go
	// out aren't sent twice.
	sweepStaleAfter = 10 * time.Minute
)

// SweepAlert is a sweep problem ops have to act on.
type SweepAlert struct {
	Kind          SweepAlertKind
	ReservationID uuid.UUID
	Chain         string
	CryptoAsset   string
	Address       string
	Destination   string
	Attempt       int
	MaxAttempts   int
	Error         string

	// SweepAlertUnrecordedFunds only: the amount beyond the recorded
	// deposits, the sweep transaction that moved it, and the sessions that
	// expired on this address recently (newest first).
	Amount          decimal.Decimal
	TxHash          string
	ExpiredSessions []ExpiredSessionHint
}

// ExpiredSessionHint is a recently expired session that used a swept
// address — a likely owner of a late payment found there.
type ExpiredSessionHint struct {
	SessionID      uuid.UUID
	ExpectedAmount *decimal.Decimal
	ExpiredAt      time.Time
}

type SweepAlertKind string

const (
	// SweepAlertGaveUp: the last allowed attempt failed; nothing retries.
	SweepAlertGaveUp SweepAlertKind = "gave_up"
	// SweepAlertGasWalletLow: the gas-funding wallet can't top the address
	// up; the sweep retries once the wallet is funded.
	SweepAlertGasWalletLow SweepAlertKind = "gas_wallet_low"
	// SweepAlertUnrecordedFunds: a confirmed sweep moved more than the
	// address's recorded deposits — normally a payment sent after its
	// session expired. The funds are safe in the sweep destination.
	SweepAlertUnrecordedFunds SweepAlertKind = "unrecorded_funds"
)

// unrecordedFloor: differences at or below this are rounding and fee dust,
// not a payment, and aren't reported.
var unrecordedFloor = map[string]decimal.Decimal{
	"BTC":  decimal.RequireFromString("0.00001"),
	"ETH":  decimal.RequireFromString("0.0001"),
	"BNB":  decimal.RequireFromString("0.0005"),
	"TRX":  decimal.NewFromInt(1),
	"USDT": decimal.RequireFromString("0.01"),
}

// expiredSessionLookback: how far back the unrecorded-funds page looks for
// expired sessions on the address.
const expiredSessionLookback = 7 * 24 * time.Hour

// SweepAlerter pages ops (settlement's Telegram). Best-effort.
type SweepAlerter interface {
	AlertSweep(ctx context.Context, alert SweepAlert) error
}

type Sweeper struct {
	store                  *Store
	stableBalanceThreshold decimal.Decimal
	stableTimeBackstop     time.Duration
	maxAttempts            int
	retryDelay             time.Duration

	chains  map[wallet.Chain]sweepChain
	alerter SweepAlerter
	wake    chan struct{}
}

// NewSweeper builds a Sweeper for the enabled chains. tronClient (gRPC,
// already Connect()-ed) signs and broadcasts Tron sweeps; without it Tron
// sweeps fail with a configuration error.
func NewSweeper(store *Store, cfg SweepConfig, chains map[wallet.Chain]ChainConfig, tronClient *wallet.TronClient, httpClient *http.Client) *Sweeper {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	s := &Sweeper{
		store:                  store,
		stableBalanceThreshold: cfg.StableBalanceThreshold,
		stableTimeBackstop:     cfg.StableTimeBackstop,
		maxAttempts:            cfg.MaxAttempts,
		retryDelay:             cfg.RetryDelay,
		chains:                 map[wallet.Chain]sweepChain{},
		wake:                   make(chan struct{}, 1),
	}
	if s.maxAttempts <= 0 {
		s.maxAttempts = defaultSweepMaxAttempts
	}
	if s.retryDelay <= 0 {
		s.retryDelay = defaultSweepRetryDelay
	}
	if cc, ok := chains[wallet.Bitcoin]; ok && cc.Enabled {
		s.chains[wallet.Bitcoin] = &btcSweepChain{api: &blockstreamClient{apiURL: cc.APIURL, client: httpClient}, client: httpClient}
	}
	if cc, ok := chains[wallet.Ethereum]; ok && cc.Enabled {
		s.chains[wallet.Ethereum] = &evmSweepChain{api: newEVMRPCClient(cc.RPCURL, wallet.Ethereum, httpClient), chain: wallet.Ethereum}
	}
	if cc, ok := chains[wallet.BSC]; ok && cc.Enabled {
		s.chains[wallet.BSC] = &evmSweepChain{api: newEVMRPCClient(cc.RPCURL, wallet.BSC, httpClient), chain: wallet.BSC}
	}
	if cc, ok := chains[wallet.Tron]; ok && cc.Enabled {
		tc := &tronSweepChain{api: &tronGridWatcherClient{apiURL: cc.APIURL, apiKey: cc.APIKey, client: httpClient}}
		if tronClient != nil { // a nil *TronClient in the interface would not compare nil
			tc.sender = tronClient
		}
		s.chains[wallet.Tron] = tc
	}
	return s
}

// CheckRPC asks each EVM chain's JSON-RPC node for its chain ID. A node on
// the wrong network (say BSC_RPC_URL pointing at Ethereum) is an error —
// sweeps there would sign for the wrong chain and every one would fail.
// An unreachable node is only logged: it may be a blip, and a failing
// sweep is retried and paged on anyway.
func (s *Sweeper) CheckRPC(ctx context.Context) error {
	for _, chain := range []wallet.Chain{wallet.Ethereum, wallet.BSC} {
		c, ok := s.chains[chain].(*evmSweepChain)
		if !ok {
			continue
		}
		rpc, ok := c.api.(*evmRPCClient)
		if !ok {
			continue
		}
		id, err := rpc.ChainID(ctx)
		if err != nil {
			log.Printf("treasury: %s rpc not reachable at startup (sweeps will retry): %v", chain, err)
			continue
		}
		if want := int64(etherscanChainID[chain]); id != want {
			return fmt.Errorf("treasury: %s rpc is on chain id %d, want %d — check %s_RPC_URL", chain, id, want, strings.ToUpper(string(chain)))
		}
	}
	return nil
}

// SetAlerter wires the ops page for sweeps that need a person.
func (s *Sweeper) SetAlerter(a SweepAlerter) { s.alerter = a }

// Chains lists the chains this sweeper can sweep.
func (s *Sweeper) Chains() []wallet.Chain {
	var out []wallet.Chain
	for _, c := range []wallet.Chain{wallet.Bitcoin, wallet.Ethereum, wallet.BSC, wallet.Tron} {
		if s.chains[c] != nil {
			out = append(out, c)
		}
	}
	return out
}

// Wake asks Run for a pass now (the watcher calls it when a deposit at one
// of our addresses confirms). Never blocks.
func (s *Sweeper) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run sweeps until ctx is canceled: once at start, then every pollInterval
// or when woken.
func (s *Sweeper) Run(ctx context.Context, pollInterval time.Duration) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		s.RunOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
	}
}

// RunOnce is one pass: close interrupted sweeps, follow open ones to the
// chain, then start sweeps for every address that is due one.
func (s *Sweeper) RunOnce(ctx context.Context) {
	if n, err := s.store.failStaleSweeps(ctx, sweepStaleAfter); err != nil {
		log.Printf("treasury: sweeper: close interrupted sweeps: %v", err)
	} else if n > 0 {
		log.Printf("treasury: sweeper: closed %d interrupted sweep(s); they will be retried", n)
	}

	open, err := s.store.listOpenSweeps(ctx)
	if err != nil {
		log.Printf("treasury: sweeper: list open sweeps: %v", err)
	}
	for _, sw := range open {
		if ctx.Err() != nil {
			return
		}
		if err := s.follow(ctx, sw); err != nil {
			log.Printf("treasury: sweeper: sweep %s (reservation %s): %v", sw.ID, sw.ReservationID, err)
		}
	}

	candidates, err := s.store.listSweepCandidates(ctx, s.stableBalanceThreshold, s.stableTimeBackstop, s.maxAttempts, s.retryDelay)
	if err != nil {
		log.Printf("treasury: sweeper: list candidates: %v", err)
		return
	}
	for _, reservationID := range candidates {
		if ctx.Err() != nil {
			return
		}
		if err := s.ExecuteSweep(ctx, reservationID); err != nil {
			log.Printf("treasury: sweeper: reservation %s: %v", reservationID, err)
		}
	}
}

// ExecuteSweep starts a sweep of reservationID's confirmed, unswept
// deposits. A no-op when there's nothing to sweep, a sweep of it is already
// open, or its attempts are used up.
func (s *Sweeper) ExecuteSweep(ctx context.Context, reservationID uuid.UUID) error {
	r, err := s.store.GetReservation(ctx, reservationID)
	if err != nil {
		return err
	}
	if r.CustodyType != CustodyTypeSelf {
		return fmt.Errorf("treasury: sweep: reservation %s is not self-custody", reservationID)
	}
	if s.store.seed == nil {
		return ErrHDWalletNotInitialized
	}
	chain, ok := wallet.ChainForNetwork(r.CryptoNetwork)
	if !ok {
		return fmt.Errorf("treasury: sweep: unknown network %q", r.CryptoNetwork)
	}

	deposits, total, err := s.store.getSweepableDeposits(ctx, reservationID)
	if err != nil {
		return err
	}
	if len(deposits) == 0 {
		return nil
	}

	req, err := s.request(ctx, chain, r.Address, r.CryptoAsset)
	if err != nil {
		return err
	}
	backend := s.chains[chain]
	if backend == nil {
		return fmt.Errorf("treasury: sweep: %s is not enabled", chain)
	}

	attempt, prevGasLow, err := s.store.sweepAttempt(ctx, reservationID)
	if err != nil {
		return err
	}
	if attempt > s.maxAttempts {
		return nil // given up; ops were paged when the last attempt failed
	}

	sw, claimed, err := s.store.claimSweep(ctx, reservationID, chain, r.CryptoAsset, total, req.Destination, attempt)
	if err != nil || !claimed {
		return err // !claimed: another sweep of it is open
	}
	return s.send(ctx, sw, backend, req, prevGasLow, false)
}

// request derives what a sweep of address needs: its key (re-derived, and
// checked against the address — see privateKeyForAddress), the
// destination, and the gas wallet's key.
func (s *Sweeper) request(ctx context.Context, chain wallet.Chain, address, asset string) (sweepRequest, error) {
	destination, err := s.store.sweepDestination(ctx, chain, address)
	if err != nil {
		return sweepRequest{}, err
	}
	priv, err := s.store.privateKeyForAddress(ctx, chain, address)
	if err != nil {
		return sweepRequest{}, fmt.Errorf("treasury: sweep: derive key: %w", err)
	}
	req := sweepRequest{Key: priv, Address: address, Asset: asset, Destination: destination}
	if chain != wallet.Bitcoin {
		if req.GasKey, err = s.store.seed.DeriveGasFundingPrivateKey(chain); err != nil {
			return sweepRequest{}, fmt.Errorf("treasury: sweep: derive gas key: %w", err)
		}
	}
	return req, nil
}

// send runs the chain half and records the outcome. afterGas: a gas
// top-up for this sweep has already confirmed, so asking for another one
// is a failure rather than a loop.
func (s *Sweeper) send(ctx context.Context, sw openSweep, backend sweepChain, req sweepRequest, prevGasLow, afterGas bool) error {
	if !sweepableAsset(wallet.Chain(sw.Chain), req.Asset) {
		// Never fall through to the native-coin path for a token we can't
		// move (it would sweep the wrong asset); fail, and page ops once
		// the attempts are used up.
		return s.fail(ctx, sw, req.Address, fmt.Errorf("treasury: sweeping %s on %s is not supported", req.Asset, sw.Chain), prevGasLow)
	}
	out, err := backend.sweep(ctx, req)
	if err == nil && out.GasTxHash != "" {
		if afterGas {
			err = errors.New("treasury: still short of gas after a confirmed top-up")
		} else {
			log.Printf("treasury: sweeper: %s %s topped up with gas (%s); sweep waits for it", sw.Chain, req.Address, out.GasTxHash)
			return s.store.markSweepAwaitingGas(ctx, sw.ID, out.GasTxHash, out.GasAmount)
		}
	}
	if err != nil {
		return s.fail(ctx, sw, req.Address, err, prevGasLow)
	}
	log.Printf("treasury: sweeper: %s %s %s -> %s sent (%s)", sw.Chain, out.Amount, sw.CryptoAsset, req.Destination, out.TxHash)
	// The sweep is out either way; failing to work out the unrecorded part
	// only costs the page.
	unrecorded, err := s.store.unrecordedFunds(ctx, sw.ID, wallet.Chain(sw.Chain), sw.CryptoAsset, req.Address, out.Balance)
	if err != nil {
		log.Printf("treasury: sweeper: sweep %s: check for unrecorded funds: %v", sw.ID, err)
	}
	if unrecorded != nil {
		log.Printf("treasury: sweeper: %s %s held %s %s beyond its recorded deposits", sw.Chain, req.Address, unrecorded, sw.CryptoAsset)
	}
	return s.store.markSweepBroadcast(ctx, sw.ID, out.TxHash, out.Amount, unrecorded)
}

// fail records a failed sweep (its deposits go back to unswept) and pages
// ops when a person is needed.
func (s *Sweeper) fail(ctx context.Context, sw openSweep, address string, cause error, prevGasLow bool) error {
	gasLow := errors.Is(cause, errGasWalletLow)
	if err := s.store.failSweep(ctx, sw.ID, cause.Error(), gasLow); err != nil {
		return err
	}
	var kind SweepAlertKind
	switch {
	case gasLow && !prevGasLow:
		kind = SweepAlertGasWalletLow
	case !gasLow && sw.Attempt >= s.maxAttempts:
		kind = SweepAlertGaveUp
	}
	if kind != "" && s.alerter != nil {
		alert := SweepAlert{
			Kind: kind, ReservationID: sw.ReservationID, Chain: sw.Chain, CryptoAsset: sw.CryptoAsset,
			Address: address, Destination: sw.Destination, Attempt: sw.Attempt, MaxAttempts: s.maxAttempts, Error: cause.Error(),
		}
		if err := s.alerter.AlertSweep(ctx, alert); err != nil {
			log.Printf("treasury: sweeper: alert ops about sweep %s: %v", sw.ID, err)
		}
	}
	return fmt.Errorf("treasury: sweep %s (attempt %d/%d): %w", sw.Chain, sw.Attempt, s.maxAttempts, cause)
}

// follow checks an open sweep's transaction (or its gas top-up) on-chain.
func (s *Sweeper) follow(ctx context.Context, sw openSweep) error {
	chain := wallet.Chain(sw.Chain)
	backend := s.chains[chain]
	if backend == nil {
		return fmt.Errorf("treasury: sweep: %s is not enabled", chain)
	}
	switch sw.Status {
	case "broadcast":
		state, err := backend.txState(ctx, sw.TxHash)
		if err != nil {
			return err
		}
		switch {
		case state == txConfirmed:
			log.Printf("treasury: sweeper: %s sweep %s confirmed", chain, sw.TxHash)
			confirmed, unrecorded, err := s.store.confirmSweep(ctx, sw.ID)
			if err != nil || !confirmed || unrecorded == nil {
				return err
			}
			s.alertUnrecorded(ctx, sw, *unrecorded)
			return nil
		case state == txFailed:
			return s.fail(ctx, sw, sw.Address, fmt.Errorf("treasury: sweep transaction %s failed on-chain", sw.TxHash), false)
		case state == txNotFound && time.Since(sw.BroadcastAt) > sweepDropAfter:
			return s.fail(ctx, sw, sw.Address, fmt.Errorf("treasury: sweep transaction %s not seen on-chain for %s; treated as dropped", sw.TxHash, sweepDropAfter), false)
		}
		return nil
	case "awaiting_gas":
		state, err := backend.txState(ctx, sw.GasTxHash)
		if err != nil {
			return err
		}
		switch {
		case state == txConfirmed:
			req, err := s.request(ctx, chain, sw.Address, sw.CryptoAsset)
			if err != nil {
				return s.fail(ctx, sw, sw.Address, err, false)
			}
			return s.send(ctx, sw, backend, req, false, true)
		case state == txFailed:
			return s.fail(ctx, sw, sw.Address, fmt.Errorf("treasury: gas top-up %s failed on-chain", sw.GasTxHash), false)
		case state == txNotFound && time.Since(sw.UpdatedAt) > sweepDropAfter:
			return s.fail(ctx, sw, sw.Address, fmt.Errorf("treasury: gas top-up %s not seen on-chain for %s; treated as dropped", sw.GasTxHash, sweepDropAfter), false)
		}
		return nil
	}
	return nil
}

// alertUnrecorded pages ops about funds a confirmed sweep moved beyond the
// address's recorded deposits. Sent once: only the sweep's confirmation,
// which happens once, calls it.
func (s *Sweeper) alertUnrecorded(ctx context.Context, sw openSweep, amount decimal.Decimal) {
	if s.alerter == nil {
		return
	}
	hints, err := s.store.expiredSessionsOnAddress(ctx, wallet.Chain(sw.Chain), sw.Address, expiredSessionLookback)
	if err != nil {
		log.Printf("treasury: sweeper: sweep %s: list expired sessions on %s: %v", sw.ID, sw.Address, err)
	}
	alert := SweepAlert{
		Kind: SweepAlertUnrecordedFunds, ReservationID: sw.ReservationID, Chain: sw.Chain, CryptoAsset: sw.CryptoAsset,
		Address: sw.Address, Destination: sw.Destination, Attempt: sw.Attempt, MaxAttempts: s.maxAttempts,
		Amount: amount, TxHash: sw.TxHash, ExpiredSessions: hints,
	}
	if err := s.alerter.AlertSweep(ctx, alert); err != nil {
		log.Printf("treasury: sweeper: alert ops about unrecorded funds in sweep %s: %v", sw.ID, err)
	}
}

// unrecordedAmount is what balance holds beyond the recorded deposits and
// the gas allowance, or nil when that is at or below floor.
func unrecordedAmount(balance, recorded, allowance, floor decimal.Decimal) *decimal.Decimal {
	extra := balance.Sub(recorded).Sub(allowance)
	if extra.LessThanOrEqual(floor) {
		return nil
	}
	return &extra
}

// --- Store-level bookkeeping ---

type sweepableDeposit struct {
	ID uuid.UUID
}

// openSweep is a treasury_sweeps row still in flight.
type openSweep struct {
	ID            uuid.UUID
	ReservationID uuid.UUID
	Chain         string
	CryptoAsset   string
	Address       string
	Destination   string
	Status        string
	TxHash        string
	GasTxHash     string
	Attempt       int
	BroadcastAt   time.Time
	UpdatedAt     time.Time
}

// getSweepableDeposits returns reservationID's confirmed deposits that are
// neither swept nor part of an open sweep.
func (s *Store) getSweepableDeposits(ctx context.Context, reservationID uuid.UUID) ([]sweepableDeposit, decimal.Decimal, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, amount FROM treasury_deposits
		 WHERE reservation_id = $1 AND status = 'confirmed' AND swept_at IS NULL AND sweep_id IS NULL`,
		reservationID,
	)
	if err != nil {
		return nil, decimal.Decimal{}, fmt.Errorf("treasury: get sweepable deposits: %w", err)
	}
	defer rows.Close()

	var deposits []sweepableDeposit
	total := decimal.Zero
	for rows.Next() {
		var d sweepableDeposit
		var amount decimal.Decimal
		if err := rows.Scan(&d.ID, &amount); err != nil {
			return nil, decimal.Decimal{}, fmt.Errorf("treasury: scan sweepable deposit: %w", err)
		}
		total = total.Add(amount)
		deposits = append(deposits, d)
	}
	if err := rows.Err(); err != nil {
		return nil, decimal.Decimal{}, fmt.Errorf("treasury: get sweepable deposits: %w", err)
	}
	return deposits, total, nil
}

// sweepAttempt returns the attempt number the next sweep of reservationID
// would be — failures since its last confirmed sweep, plus one; failures
// for want of gas-wallet funds don't count — and whether its latest sweep
// failed for want of gas-wallet funds (so that page isn't repeated).
func (s *Store) sweepAttempt(ctx context.Context, reservationID uuid.UUID) (int, bool, error) {
	var failures int
	var lastGasLow bool
	err := s.pool.QueryRow(ctx,
		`SELECT
		   (SELECT count(*) FROM treasury_sweeps f
		     WHERE f.reservation_id = $1 AND f.status = 'failed' AND NOT f.gas_wallet_low
		       AND f.created_at > COALESCE((SELECT max(c.created_at) FROM treasury_sweeps c
		                                     WHERE c.reservation_id = $1 AND c.status = 'confirmed'), '-infinity')),
		   COALESCE((SELECT l.gas_wallet_low FROM treasury_sweeps l
		              WHERE l.reservation_id = $1 ORDER BY l.created_at DESC, l.id DESC LIMIT 1), false)`,
		reservationID,
	).Scan(&failures, &lastGasLow)
	if err != nil {
		return 0, false, fmt.Errorf("treasury: count sweep attempts: %w", err)
	}
	return failures + 1, lastGasLow, nil
}

// claimSweep opens a sweep of reservationID and links its sweepable
// deposits to it, atomically. claimed is false when another sweep of it is
// already open (the one-open-sweep index).
func (s *Store) claimSweep(ctx context.Context, reservationID uuid.UUID, chain wallet.Chain, cryptoAsset string, amount decimal.Decimal, destination string, attempt int) (openSweep, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return openSweep{}, false, fmt.Errorf("treasury: claim sweep: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	sw := openSweep{ReservationID: reservationID, Chain: string(chain), CryptoAsset: cryptoAsset, Destination: destination, Status: "pending", Attempt: attempt}
	err = tx.QueryRow(ctx,
		`INSERT INTO treasury_sweeps (reservation_id, chain, crypto_asset, amount, destination_address, status, attempt)
		 VALUES ($1, $2, $3, $4, $5, 'pending', $6)
		 ON CONFLICT (reservation_id) WHERE status IN ('pending', 'awaiting_gas', 'broadcast') DO NOTHING
		 RETURNING id`,
		reservationID, string(chain), cryptoAsset, amount, destination, attempt,
	).Scan(&sw.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return openSweep{}, false, nil
	}
	if err != nil {
		return openSweep{}, false, fmt.Errorf("treasury: claim sweep: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE treasury_deposits SET sweep_id = $2, updated_at = now()
		 WHERE reservation_id = $1 AND status = 'confirmed' AND swept_at IS NULL AND sweep_id IS NULL`,
		reservationID, sw.ID,
	); err != nil {
		return openSweep{}, false, fmt.Errorf("treasury: link deposits to sweep: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return openSweep{}, false, fmt.Errorf("treasury: claim sweep: %w", err)
	}
	return sw, true, nil
}

func (s *Store) markSweepBroadcast(ctx context.Context, sweepID uuid.UUID, txHash string, amount decimal.Decimal, unrecorded *decimal.Decimal) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE treasury_sweeps SET status = 'broadcast', tx_hash = $2, amount = $3, unrecorded_amount = $4,
		   broadcast_at = now(), error = NULL, updated_at = now()
		 WHERE id = $1`,
		sweepID, txHash, amount, unrecorded,
	)
	if err != nil {
		return fmt.Errorf("treasury: record sweep broadcast: %w", err)
	}
	return nil
}

func (s *Store) markSweepAwaitingGas(ctx context.Context, sweepID uuid.UUID, gasTxHash string, gasAmount decimal.Decimal) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE treasury_sweeps SET status = 'awaiting_gas', gas_tx_hash = $2, gas_top_up_amount = $3, updated_at = now() WHERE id = $1`,
		sweepID, gasTxHash, gasAmount,
	)
	if err != nil {
		return fmt.Errorf("treasury: record sweep gas top-up: %w", err)
	}
	return nil
}

// confirmSweep closes a sweep whose transaction confirmed and marks its
// deposits swept. confirmed is false when the sweep was no longer open
// (already confirmed or failed); unrecorded is the amount it moved beyond
// the recorded deposits, if any.
func (s *Store) confirmSweep(ctx context.Context, sweepID uuid.UUID) (confirmed bool, unrecorded *decimal.Decimal, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, nil, fmt.Errorf("treasury: confirm sweep: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	err = tx.QueryRow(ctx,
		`UPDATE treasury_sweeps SET status = 'confirmed', confirmed_at = now(), updated_at = now()
		 WHERE id = $1 AND status = 'broadcast'
		 RETURNING unrecorded_amount`,
		sweepID,
	).Scan(&unrecorded)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("treasury: confirm sweep: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE treasury_deposits SET swept_at = now(), updated_at = now() WHERE sweep_id = $1 AND swept_at IS NULL`,
		sweepID,
	); err != nil {
		return false, nil, fmt.Errorf("treasury: mark deposits swept: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, nil, fmt.Errorf("treasury: confirm sweep: %w", err)
	}
	return true, unrecorded, nil
}

// unrecordedFunds is what a sweep of address found beyond what we know
// about (see unrecordedAmount), or nil. Known: the address's unswept
// deposits of the asset on this chain — confirmed ones, and detected ones
// on a reservation still open (a deposit seen only as its session expired
// is late too) — and, for the chain's native coin, the gas sent to the
// address for token sweeps since its last confirmed native sweep (what's
// left of it is still there).
func (s *Store) unrecordedFunds(ctx context.Context, sweepID uuid.UUID, chain wallet.Chain, asset, address string, balance decimal.Decimal) (*decimal.Decimal, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT d.amount, r.crypto_network
		 FROM treasury_deposits d
		 JOIN treasury_address_reservations r ON r.id = d.reservation_id
		 WHERE r.address = $1 AND upper(d.crypto_asset) = upper($2) AND d.swept_at IS NULL
		   AND (d.status = 'confirmed' OR (d.status = 'detected' AND r.status = 'reserved'))`,
		address, asset,
	)
	if err != nil {
		return nil, fmt.Errorf("treasury: recorded deposits on %s: %w", address, err)
	}
	type row struct {
		Amount  decimal.Decimal
		Network string
	}
	deposits, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil {
		return nil, fmt.Errorf("treasury: recorded deposits on %s: %w", address, err)
	}
	recorded := decimal.Zero
	for _, d := range deposits {
		if c, _ := wallet.ChainForNetwork(d.Network); c == chain { // ETH and BSC share addresses
			recorded = recorded.Add(d.Amount)
		}
	}

	allowance := decimal.Zero
	if strings.EqualFold(asset, nativeAsset[chain]) {
		err := s.pool.QueryRow(ctx,
			`SELECT COALESCE(SUM(g.gas_top_up_amount), 0)
			 FROM treasury_sweeps g
			 JOIN treasury_address_reservations gr ON gr.id = g.reservation_id
			 WHERE gr.address = $1 AND g.chain = $2 AND g.gas_top_up_amount IS NOT NULL AND g.id <> $4
			   AND g.created_at > COALESCE((
			     SELECT max(n.created_at) FROM treasury_sweeps n
			     JOIN treasury_address_reservations nr ON nr.id = n.reservation_id
			     WHERE nr.address = $1 AND n.chain = $2 AND n.status = 'confirmed' AND upper(n.crypto_asset) = upper($3)
			   ), '-infinity')`,
			address, string(chain), asset, sweepID,
		).Scan(&allowance)
		if err != nil {
			return nil, fmt.Errorf("treasury: gas left on %s: %w", address, err)
		}
	}

	floor, ok := unrecordedFloor[strings.ToUpper(asset)]
	if !ok && isStableAsset(asset) {
		floor = unrecordedFloor["USDT"]
	}
	return unrecordedAmount(balance, recorded, allowance, floor), nil
}

// expiredSessionsOnAddress lists sessions on address (this chain) that
// expired within lookback, newest first, at most five.
func (s *Store) expiredSessionsOnAddress(ctx context.Context, chain wallet.Chain, address string, lookback time.Duration) ([]ExpiredSessionHint, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT s.id, r.expected_amount, s.updated_at, r.crypto_network
		 FROM sessions s
		 JOIN treasury_address_reservations r ON r.id = s.deposit_reservation_id
		 WHERE r.address = $1 AND s.status = 'expired' AND s.updated_at > $2
		 ORDER BY s.updated_at DESC
		 LIMIT 20`,
		address, time.Now().Add(-lookback),
	)
	if err != nil {
		return nil, fmt.Errorf("treasury: expired sessions on %s: %w", address, err)
	}
	defer rows.Close()
	var out []ExpiredSessionHint
	for rows.Next() {
		var h ExpiredSessionHint
		var network string
		if err := rows.Scan(&h.SessionID, &h.ExpectedAmount, &h.ExpiredAt, &network); err != nil {
			return nil, fmt.Errorf("treasury: scan expired session: %w", err)
		}
		if c, _ := wallet.ChainForNetwork(network); c == chain && len(out) < 5 {
			out = append(out, h)
		}
	}
	return out, rows.Err()
}

// failSweep closes an open sweep as failed and returns its deposits to
// unswept, for the next attempt.
func (s *Store) failSweep(ctx context.Context, sweepID uuid.UUID, reason string, gasWalletLow bool) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("treasury: fail sweep: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`UPDATE treasury_sweeps SET status = 'failed', error = $2, gas_wallet_low = $3, updated_at = now()
		 WHERE id = $1 AND status IN ('pending', 'awaiting_gas', 'broadcast')`,
		sweepID, reason, gasWalletLow,
	); err != nil {
		return fmt.Errorf("treasury: fail sweep: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE treasury_deposits SET sweep_id = NULL, updated_at = now() WHERE sweep_id = $1 AND swept_at IS NULL`,
		sweepID,
	); err != nil {
		return fmt.Errorf("treasury: unlink deposits from failed sweep: %w", err)
	}
	return tx.Commit(ctx)
}

// failStaleSweeps fails sweeps left 'pending' longer than after.
func (s *Store) failStaleSweeps(ctx context.Context, after time.Duration) (int, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM treasury_sweeps WHERE status = 'pending' AND updated_at < $1`,
		time.Now().Add(-after),
	)
	if err != nil {
		return 0, fmt.Errorf("treasury: list stale sweeps: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, fmt.Errorf("treasury: list stale sweeps: %w", err)
	}
	for _, id := range ids {
		if err := s.failSweep(ctx, id, "interrupted before the transaction was recorded as sent", false); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

func (s *Store) listOpenSweeps(ctx context.Context) ([]openSweep, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT s.id, s.reservation_id, COALESCE(s.chain, ''), s.crypto_asset, r.address, s.destination_address, s.status,
		        COALESCE(s.tx_hash, ''), COALESCE(s.gas_tx_hash, ''), s.attempt,
		        COALESCE(s.broadcast_at, s.updated_at), s.updated_at, r.crypto_network
		 FROM treasury_sweeps s
		 JOIN treasury_address_reservations r ON r.id = s.reservation_id
		 WHERE s.status IN ('awaiting_gas', 'broadcast')
		 ORDER BY s.created_at`,
	)
	if err != nil {
		return nil, fmt.Errorf("treasury: list open sweeps: %w", err)
	}
	defer rows.Close()
	var out []openSweep
	for rows.Next() {
		var sw openSweep
		var network string
		if err := rows.Scan(&sw.ID, &sw.ReservationID, &sw.Chain, &sw.CryptoAsset, &sw.Address, &sw.Destination, &sw.Status,
			&sw.TxHash, &sw.GasTxHash, &sw.Attempt, &sw.BroadcastAt, &sw.UpdatedAt, &network); err != nil {
			return nil, fmt.Errorf("treasury: scan open sweep: %w", err)
		}
		if sw.Chain == "" { // a sweep from before migration 000047
			chain, _ := wallet.ChainForNetwork(network)
			sw.Chain = string(chain)
		}
		out = append(out, sw)
	}
	return out, rows.Err()
}

// listSweepCandidates returns self-custody reservations due a sweep: with
// confirmed deposits not swept or being swept, no sweep open, no failure in
// the last retryDelay, and attempts left. Volatile assets are due at once;
// stable ones once the unswept total reaches balanceThreshold or the oldest
// unswept deposit is timeBackstop old.
func (s *Store) listSweepCandidates(ctx context.Context, balanceThreshold decimal.Decimal, timeBackstop time.Duration, maxAttempts int, retryDelay time.Duration) ([]uuid.UUID, error) {
	rows, err := s.pool.Query(ctx,
		`WITH unswept AS (
		   SELECT d.reservation_id,
		          bool_or(d.crypto_asset ILIKE 'USDT%') AS stable,
		          SUM(d.amount) AS total,
		          MIN(d.confirmed_at) AS oldest
		   FROM treasury_deposits d
		   JOIN treasury_address_reservations r ON r.id = d.reservation_id
		   WHERE d.status = 'confirmed' AND d.swept_at IS NULL AND d.sweep_id IS NULL
		     AND r.custody_type = 'self_custody'
		   GROUP BY d.reservation_id
		 )
		 SELECT u.reservation_id
		 FROM unswept u
		 WHERE (NOT u.stable OR u.total >= $1 OR u.oldest <= $2)
		   AND NOT EXISTS (SELECT 1 FROM treasury_sweeps o
		                    WHERE o.reservation_id = u.reservation_id AND o.status IN ('pending', 'awaiting_gas', 'broadcast'))
		   AND NOT EXISTS (SELECT 1 FROM treasury_sweeps f
		                    WHERE f.reservation_id = u.reservation_id AND f.status = 'failed' AND f.updated_at > $3)
		   AND (SELECT count(*) FROM treasury_sweeps f
		         WHERE f.reservation_id = u.reservation_id AND f.status = 'failed' AND NOT f.gas_wallet_low
		           AND f.created_at > COALESCE((SELECT max(c.created_at) FROM treasury_sweeps c
		                                         WHERE c.reservation_id = u.reservation_id AND c.status = 'confirmed'), '-infinity')) < $4
		 ORDER BY u.oldest`,
		balanceThreshold, time.Now().Add(-timeBackstop), time.Now().Add(-retryDelay), maxAttempts,
	)
	if err != nil {
		return nil, fmt.Errorf("treasury: list sweep candidates: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("treasury: list sweep candidates: %w", err)
	}
	return ids, nil
}

// hexAddressInto decodes a "0x"-prefixed 20-byte hex address into dst —
// EVM addresses are ASCII-hex, unlike BTC/Tron's Base58Check.
func hexAddressInto(address string, dst *[20]byte) error {
	trimmed := strings.TrimPrefix(address, "0x")
	decoded, err := hex.DecodeString(trimmed)
	if err != nil {
		return fmt.Errorf("treasury: decode address %q: %w", address, err)
	}
	if len(decoded) != 20 {
		return fmt.Errorf("treasury: address %q is not 20 bytes", address)
	}
	copy(dst[:], decoded)
	return nil
}
