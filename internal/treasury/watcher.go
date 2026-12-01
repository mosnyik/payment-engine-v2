package treasury

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// usdtContractAddress is the canonical, well-known Tether USDT contract per
// chain — stable, public values (not something that changes), same
// fixed-constant treatment providers.go gives erc20TransferSelector.
var usdtContractAddress = map[wallet.Chain]string{
	wallet.Ethereum: "0xdAC17F958D2ee523a2206206994597C13D831ec7",
	wallet.BSC:      "0x55d398326f99059fF775485246999027B3197955",
	wallet.Tron:     "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
}

// ChainTransaction is one relevant transaction a chain watcher client
// reports at a deposit address.
type ChainTransaction struct {
	TxID        string
	CryptoAsset string // e.g. "BTC", "ETH", "USDT"
	Amount      decimal.Decimal
	Confirmed   bool  // the chain's own view of confirmed-vs-mempool
	BlockHeight int64 // 0 if unconfirmed; confirmations are computed by the
	// watcher orchestrator as tipHeight-BlockHeight+1, uniformly across
	// chains, rather than trusting each API's own confirmation count —
	// one policy application point instead of three.

	// IsRBF is true when a Bitcoin transaction's inputs signal
	// replace-by-fee eligibility (BIP125: any input's sequence number is
	// below 0xFFFFFFFE) — such a transaction can still be replaced by a
	// competing, fee-bumped transaction sending elsewhere, right up until
	// enough confirmations bury it. Always false for chains with no such
	// pre-confirmation replacement mechanism (see pollOnce's use of it).
	IsRBF bool

	// BlockTime is when the transaction was mined; zero while it is still
	// unmined. The payment-window rule (deposit_matching.go) only accepts a
	// transaction mined after its reservation was made, so an unmined one
	// is matched on SeenAt instead.
	BlockTime time.Time

	// SeenAt is when the watcher first saw this transaction at the address
	// (treasury_tx_sightings) — filled in by pollOnce, not by the chain
	// clients. It stands in for BlockTime in the payment-window rule while
	// the transaction is unmined.
	SeenAt time.Time

	// Inputs are the outputs this transaction spends — Bitcoin only. Kept
	// in the deposit's stored payload so a replace-by-fee replacement
	// (another transaction spending one of them) can be detected after the
	// original disappears (rbf_review.go).
	Inputs []TxInput `json:",omitempty"`
}

// dustThreshold is the minimum deposit amount per chain pollOnce will act
// on — ISP §7's "dust filtering" fraud check, ported from v1's fixed
// per-chain values (same numbers, deliberately not reinvented). A deposit
// below this is never recorded: dust amounts are a known technique for
// probing/deanonymizing an address rather than a real payment attempt, and
// are indistinguishable from noise at these sizes anyway.
var dustThreshold = map[wallet.Chain]decimal.Decimal{
	wallet.Bitcoin:  decimal.New(1, -5), // 0.00001 BTC (1000 sats)
	wallet.Ethereum: decimal.New(1, -4), // 0.0001 ETH
	wallet.BSC:      decimal.New(1, -4), // 0.0001 BNB
	wallet.Tron:     decimal.New(1, -1), // 0.1 TRX
}

// chainWatcherClient is implemented once per chain — real HTTP/gRPC
// clients below, a fake in watcher_test.go via httptest fixtures.
type chainWatcherClient interface {
	ListIncomingTransactions(ctx context.Context, address string) ([]ChainTransaction, error)
	TipHeight(ctx context.Context) (int64, error)
}

// Watcher polls currently-open self-custody and tenant-provided
// reservations for deposits — on-demand, like v1 (only addresses we've
// issued are polled, never a global chain scan). Ticker-driven, and woken
// immediately when a new address is issued (Wake, ListenForNewReservations).
// Runs in its own process (cmd/watcher).
type Watcher struct {
	store        *Store
	pollInterval time.Duration
	// maxWatchAge: an address with no payment seen this long after it was
	// issued is no longer polled (zero: no limit).
	maxWatchAge time.Duration
	// wake triggers an immediate poll (buffered 1: wakes coalesce).
	wake             chan struct{}
	clients          map[wallet.Chain]chainWatcherClient
	minConfirmations map[wallet.Chain]int
	// opsAlerter, when set, pages ops when a matched Bitcoin deposit is
	// replaced by fee (rbf_review.go). Optional, best-effort.
	opsAlerter OpsAlerter
	// sweeper is optional — when set, a volatile-asset deposit triggers an
	// immediate sweep as soon as it's confirmed (see pollOnce). Stable
	// assets never sweep from here; they're picked up by
	// Sweeper.RunBatchSweep on its own schedule.
	sweeper *Sweeper
}

// SetSweeper wires immediate-sweep-on-confirmation for volatile assets.
// Optional — a Watcher with no Sweeper set just tracks deposit state and
// never sweeps, same as before this existed.
func (w *Watcher) SetSweeper(s *Sweeper) {
	w.sweeper = s
}

func NewWatcher(store *Store, cfg WatcherConfig, chains map[wallet.Chain]ChainConfig, httpClient *http.Client) *Watcher {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	clients := make(map[wallet.Chain]chainWatcherClient)
	minConfirmations := make(map[wallet.Chain]int)
	for chain, cc := range chains {
		if !cc.Enabled {
			continue
		}
		minConfirmations[chain] = cc.MinConfirmations
		switch chain {
		case wallet.Bitcoin:
			clients[chain] = &blockstreamClient{apiURL: cc.APIURL, client: httpClient}
		case wallet.Ethereum, wallet.BSC:
			clients[chain] = &etherscanClient{apiURL: cc.APIURL, apiKey: cc.APIKey, chain: chain, client: httpClient}
		case wallet.Tron:
			clients[chain] = &tronGridWatcherClient{apiURL: cc.APIURL, apiKey: cc.APIKey, client: httpClient}
		}
	}
	return &Watcher{
		store:            store,
		pollInterval:     cfg.PollInterval,
		maxWatchAge:      cfg.MaxWatchAge,
		clients:          clients,
		minConfirmations: minConfirmations,
		wake:             make(chan struct{}, 1),
	}
}

// Chains lists the chains this watcher has a client for (enabled in config).
func (w *Watcher) Chains() []wallet.Chain {
	out := make([]wallet.Chain, 0, len(w.clients))
	for c := range w.clients {
		out = append(out, c)
	}
	return out
}

// Wake asks for a poll now instead of at the next tick — called when a new
// address is issued. Never blocks; wakes that arrive during a poll coalesce
// into one more poll.
func (w *Watcher) Wake() {
	if w.wake == nil {
		return
	}
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Run polls once straight away, then every PollInterval and whenever Wake
// is called, until ctx is canceled.
func (w *Watcher) Run(ctx context.Context) {
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()
	w.pollOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-w.wake:
		}
		w.pollOnce(ctx)
	}
}

// pollOnce checks every currently-open watchable reservation once (both
// self-custody and tenant-provided — see listOpenWatchableReservations). A
// failure on one reservation or chain is logged and skipped, never fatal
// to the loop — matches rate's GetAllQuotes "a failing provider is
// skipped, not fatal" precedent.
func (w *Watcher) pollOnce(ctx context.Context) {
	reservations, err := w.store.listOpenWatchableReservations(ctx, w.maxWatchAge)
	if err != nil {
		log.Printf("treasury: watcher: list open reservations: %v", err)
		return
	}

	tipCache := make(map[wallet.Chain]int64)
	for _, r := range reservations {
		chain, _ := wallet.ChainForNetwork(r.CryptoNetwork)
		client, ok := w.clients[chain]
		if !ok {
			continue
		}

		tip, ok := tipCache[chain]
		if !ok {
			var err error
			tip, err = client.TipHeight(ctx)
			if err != nil {
				log.Printf("treasury: watcher: get tip height for %s: %v", chain, err)
				continue
			}
			tipCache[chain] = tip
		}

		txs, err := client.ListIncomingTransactions(ctx, r.Address)
		if err != nil {
			log.Printf("treasury: watcher: list transactions for %s %s: %v", chain, r.Address, err)
			continue
		}

		// Fake-token / wrong-asset and dust filtering happen first, so
		// neither can ever be matched to a reservation.
		eligible := make([]ChainTransaction, 0, len(txs))
		for _, tx := range txs {
			// Only accept a transaction carrying exactly the asset this
			// reservation was issued for. A client's own query already
			// scopes token transfers to the real contract address (see
			// usdtContractAddress above), but this reservation-level check
			// also catches a depositor sending the address's *native* coin
			// when the reservation expects a token (or vice versa).
			if tx.CryptoAsset != r.CryptoAsset {
				log.Printf("treasury: watcher: ignoring %s deposit %s to reservation %s (expected %s)", tx.CryptoAsset, tx.TxID, r.ID, r.CryptoAsset)
				continue
			}
			if threshold, ok := dustThreshold[chain]; ok && tx.Amount.LessThan(threshold) {
				log.Printf("treasury: watcher: ignoring dust deposit %s (%s %s) to reservation %s", tx.TxID, tx.Amount, tx.CryptoAsset, r.ID)
				continue
			}
			eligible = append(eligible, tx)
		}

		// First-seen times stand in for the block time of unmined
		// transactions in the payment-window rule.
		seen, err := w.store.recordSightings(ctx, r.CryptoNetwork, r.Address, eligible)
		if err != nil {
			log.Printf("treasury: watcher: record sightings for reservation %s: %v", r.ID, err)
			continue
		}
		for i := range eligible {
			eligible[i].SeenAt = seen[eligible[i].TxID]
		}

		// Once a reservation has its transaction it never switches to
		// another one: only that same hash is followed to confirmation. If
		// the explorer's index lags and the hash is missing from this
		// listing, wait for the next poll rather than look elsewhere.
		matched, err := w.store.currentDeposit(ctx, r.ID)
		if err != nil {
			log.Printf("treasury: watcher: load matched deposit for reservation %s: %v", r.ID, err)
			continue
		}
		if matched != nil && matched.Status == "replaced" {
			// Replaced by fee: wait for, or act on, the ops verdict.
			w.followReplacedDeposit(ctx, chain, tip, r, matched, eligible)
			continue
		}
		if matched != nil {
			tx, ok := findTx(eligible, matched.TxRef)
			if !ok {
				// Either the explorer's index lags (wait), or an unmined
				// Bitcoin payment was replaced by fee (rbf_review.go).
				if !w.checkReplaced(ctx, chain, client, r, matched, eligible) {
					log.Printf("treasury: watcher: matched tx %s for reservation %s not in %s listing yet; will recheck", matched.TxRef, r.ID, chain)
				}
				continue
			}
			if _, err := w.recordDeposit(ctx, chain, tip, r, tx); err != nil {
				log.Printf("treasury: watcher: record deposit %s: %v", tx.TxID, err)
			}
			continue
		}

		// No transaction yet: take the best one inside the payment window
		// (mined, or first seen in the mempool, after the reservation) that
		// no other reservation has claimed.
		var inWindow []ChainTransaction
		for _, tx := range eligible {
			if withinPaymentWindow(tx, r.ReservedAt) {
				inWindow = append(inWindow, tx)
			}
		}
		if len(inWindow) == 0 {
			continue
		}
		claimedElsewhere, err := w.store.claimedTxRefs(ctx, r.CryptoNetwork, inWindow)
		if err != nil {
			log.Printf("treasury: watcher: load claimed txs for reservation %s: %v", r.ID, err)
			continue
		}
		var candidates []ChainTransaction
		for _, tx := range inWindow {
			if !claimedElsewhere[tx.TxID] {
				candidates = append(candidates, tx)
			}
		}
		for _, tx := range rankDepositCandidates(candidates, r.ExpectedAmount) {
			claimed, err := w.recordDeposit(ctx, chain, tip, r, tx)
			if err != nil {
				log.Printf("treasury: watcher: record deposit %s: %v", tx.TxID, err)
				break
			}
			if claimed {
				break
			}
			// Lost a race to another reservation for this tx; try the next.
		}
	}
}

// recordDeposit claims tx for reservation r (or advances it toward
// confirmed when r already owns it), then runs the custody-specific
// follow-up: an immediate sweep for confirmed volatile self-custody
// deposits, a tenant webhook for tenant-provided ones. claimed is false
// when another reservation already owns tx — nothing is written or sent.
func (w *Watcher) recordDeposit(ctx context.Context, chain wallet.Chain, tip int64, r AddressReservation, tx ChainTransaction) (bool, error) {
	requiredConfirmations := w.minConfirmations[chain]
	if chain == wallet.Bitcoin && tx.IsRBF {
		// An RBF-signaled transaction can still be replaced by a
		// competing, fee-bumped one before enough blocks bury it —
		// require extra confirmations before this is ever treated as
		// settled, same floor v1 applied.
		requiredConfirmations = max(requiredConfirmations, 3)
	}

	status := "detected"
	if tx.Confirmed {
		confirmations := tip - tx.BlockHeight + 1
		if int(confirmations) >= requiredConfirmations {
			status = "confirmed"
		}
	}
	var blockTime *time.Time
	if !tx.BlockTime.IsZero() {
		bt := tx.BlockTime
		blockTime = &bt
	}
	payload, _ := json.Marshal(tx)
	claimed, err := w.store.claimDepositTransition(ctx, r.ID, status, tx.Amount, tx.TxID, blockTime, payload)
	if err != nil || !claimed {
		return claimed, err
	}

	switch r.CustodyType {
	case CustodyTypeSelf:
		// Sweeping calls wallet.DerivePrivateKey — only ever safe for a
		// self-custody reservation, never tenant-provided (we hold no key
		// for those).
		if status == "confirmed" && w.sweeper != nil && !isStableAsset(tx.CryptoAsset) {
			if err := w.sweeper.ExecuteSweep(ctx, r.ID); err != nil {
				log.Printf("treasury: watcher: immediate sweep for reservation %s: %v", r.ID, err)
			}
		}
	case CustodyTypeTenantProvided:
		// No sweep, ever — monitoring + webhook confirmation only (the
		// platform holds no key for a tenant-supplied wallet). Notify on
		// both a fresh detection and a confirmation.
		if w.store.tenantWebhooks != nil {
			if err := w.store.notifyTenant(ctx, r.TenantID, "deposit."+status, r, tx); err != nil {
				log.Printf("treasury: watcher: notify tenant for reservation %s: %v", r.ID, err)
			}
		}
	}
	return true, nil
}

func findTx(txs []ChainTransaction, txID string) (ChainTransaction, bool) {
	for _, tx := range txs {
		if tx.TxID == txID {
			return tx, true
		}
	}
	return ChainTransaction{}, false
}

// listOpenWatchableReservations returns every reservation the watcher
// should poll on-chain: self-custody (we derived the address, we sweep
// it) and tenant-provided (we monitor it, we never sweep it — see
// pollOnce's custody-type switch). Busha (partner_custodied) is excluded
// — it's webhook-driven from Busha's side, never polled by us.
//
// Watching starts when the address is issued and stops once its deposit is
// confirmed (a reservation only ever follows its one matched transaction),
// or — when maxAge is set — once maxAge has passed with no payment seen at
// all, so abandoned sessions don't poll explorers forever. A payment
// already detected (or under replace-by-fee review) is followed to the end
// however long it takes.
func (s *Store) listOpenWatchableReservations(ctx context.Context, maxAge time.Duration) ([]AddressReservation, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT r.id, r.tenant_id, r.corridor_id, r.provider_name, r.custody_type, r.crypto_asset, r.crypto_network,
		        r.address, r.address_tag, r.provider_reference, r.status, r.reserved_at, r.released_at, r.expected_amount
		 FROM treasury_address_reservations r
		 WHERE r.status = 'reserved' AND r.custody_type IN ('self_custody', 'tenant_provided')
		   AND NOT EXISTS (SELECT 1 FROM treasury_deposits d WHERE d.reservation_id = r.id AND d.status = 'confirmed')
		   AND ($1::bigint = 0
		        OR r.reserved_at > now() - make_interval(secs => $1::bigint)
		        OR EXISTS (SELECT 1 FROM treasury_deposits d WHERE d.reservation_id = r.id AND d.status IN ('detected', 'replaced')))
		 ORDER BY r.reserved_at`,
		int64(maxAge/time.Second),
	)
	if err != nil {
		return nil, fmt.Errorf("treasury: list open watchable reservations: %w", err)
	}
	defer rows.Close()

	var out []AddressReservation
	for rows.Next() {
		var r AddressReservation
		var custodyType string
		if err := rows.Scan(&r.ID, &r.TenantID, &r.CorridorID, &r.ProviderName, &custodyType, &r.CryptoAsset, &r.CryptoNetwork,
			&r.Address, &r.AddressTag, &r.ProviderReference, &r.Status, &r.ReservedAt, &r.ReleasedAt, &r.ExpectedAmount); err != nil {
			return nil, fmt.Errorf("treasury: scan reservation: %w", err)
		}
		r.CustodyType = CustodyType(custodyType)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("treasury: list open watchable reservations: %w", err)
	}
	return out, nil
}

// --- Bitcoin: Blockstream / any Esplora-compatible REST API ---

type blockstreamClient struct {
	apiURL string
	client *http.Client
}

type blockstreamTx struct {
	TxID   string `json:"txid"`
	Status struct {
		Confirmed   bool  `json:"confirmed"`
		BlockHeight int64 `json:"block_height"`
		BlockTime   int64 `json:"block_time"` // unix seconds; absent while unconfirmed
	} `json:"status"`
	Vin []struct {
		TxID string `json:"txid"`
		Vout uint32 `json:"vout"`
		// Sequence below 0xFFFFFFFE (BIP125) signals this input opts into
		// replace-by-fee — see isRBFEnabled below.
		Sequence uint32 `json:"sequence"`
	} `json:"vin"`
	Vout []struct {
		ScriptPubKeyAddress string `json:"scriptpubkey_address"`
		Value               int64  `json:"value"` // satoshis
	} `json:"vout"`
}

// isRBFEnabled reports whether any of tx's inputs signal BIP125
// replace-by-fee eligibility. A single such input is enough — Bitcoin Core
// itself treats a transaction as replaceable if any input does.
func (tx blockstreamTx) isRBFEnabled() bool {
	for _, vin := range tx.Vin {
		if vin.Sequence < 0xfffffffe {
			return true
		}
	}
	return false
}

func (c *blockstreamClient) ListIncomingTransactions(ctx context.Context, address string) ([]ChainTransaction, error) {
	body, err := c.get(ctx, "/address/"+address+"/txs")
	if err != nil {
		return nil, err
	}
	var txs []blockstreamTx
	if err := json.Unmarshal(body, &txs); err != nil {
		return nil, fmt.Errorf("treasury: parse blockstream response: %w", err)
	}

	var out []ChainTransaction
	for _, tx := range txs {
		var total int64
		for _, v := range tx.Vout {
			if v.ScriptPubKeyAddress == address {
				total += v.Value
			}
		}
		if total == 0 {
			continue // no output to this address — not a deposit to it
		}
		out = append(out, ChainTransaction{
			TxID:        tx.TxID,
			CryptoAsset: "BTC",
			Amount:      decimal.New(total, -8),
			Confirmed:   tx.Status.Confirmed,
			BlockHeight: tx.Status.BlockHeight,
			IsRBF:       tx.isRBFEnabled(),
			BlockTime:   unixSecondsOrZero(tx.Status.BlockTime),
			Inputs:      tx.inputs(),
		})
	}
	return out, nil
}

func (tx blockstreamTx) inputs() []TxInput {
	out := make([]TxInput, 0, len(tx.Vin))
	for _, vin := range tx.Vin {
		if vin.TxID == "" {
			continue
		}
		out = append(out, TxInput{TxID: vin.TxID, Vout: vin.Vout})
	}
	return out
}

// SpentBy reports which transaction spends output vout of txid, if any —
// Esplora's /tx/{txid}/outspend/{vout}, mempool included.
func (c *blockstreamClient) SpentBy(ctx context.Context, txid string, vout uint32) (string, bool, error) {
	body, err := c.get(ctx, fmt.Sprintf("/tx/%s/outspend/%d", txid, vout))
	if err != nil {
		return "", false, err
	}
	var out struct {
		Spent bool   `json:"spent"`
		TxID  string `json:"txid"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", false, fmt.Errorf("treasury: parse blockstream outspend response: %w", err)
	}
	return out.TxID, out.Spent, nil
}

type blockstreamUTXO struct {
	TxID   string `json:"txid"`
	Vout   uint32 `json:"vout"`
	Value  int64  `json:"value"`
	Status struct {
		Confirmed bool `json:"confirmed"`
	} `json:"status"`
}

// ListUTXOs returns address's spendable (confirmed) outputs, for sweep.go
// to build a sweep transaction from.
func (c *blockstreamClient) ListUTXOs(ctx context.Context, address string) ([]wallet.BTCUTXO, error) {
	body, err := c.get(ctx, "/address/"+address+"/utxo")
	if err != nil {
		return nil, err
	}
	var utxos []blockstreamUTXO
	if err := json.Unmarshal(body, &utxos); err != nil {
		return nil, fmt.Errorf("treasury: parse blockstream utxo response: %w", err)
	}
	var out []wallet.BTCUTXO
	for _, u := range utxos {
		if !u.Status.Confirmed {
			continue
		}
		out = append(out, wallet.BTCUTXO{TxID: u.TxID, Vout: u.Vout, AmountSats: u.Value})
	}
	return out, nil
}

func (c *blockstreamClient) TipHeight(ctx context.Context) (int64, error) {
	body, err := c.get(ctx, "/blocks/tip/height")
	if err != nil {
		return 0, err
	}
	height, err := strconv.ParseInt(strings.TrimSpace(string(body)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("treasury: parse blockstream tip height %q: %w", body, err)
	}
	return height, nil
}

func (c *blockstreamClient) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiURL+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("treasury: call blockstream %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("treasury: read blockstream response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("treasury: blockstream %s returned status %d: %s", path, resp.StatusCode, body)
	}
	return body, nil
}

// --- Ethereum/BSC: Etherscan V2 unified API (chainid selects the chain) ---

var etherscanChainID = map[wallet.Chain]int{
	wallet.Ethereum: 1,
	wallet.BSC:      56,
}

type etherscanClient struct {
	apiURL string // defaults to https://api.etherscan.io/v2/api if empty
	apiKey string
	chain  wallet.Chain
	client *http.Client
}

type etherscanTxListResponse struct {
	Status string              `json:"status"`
	Result []etherscanNativeTx `json:"result"`
}

type etherscanNativeTx struct {
	Hash        string `json:"hash"`
	To          string `json:"to"`
	Value       string `json:"value"` // wei, decimal string
	BlockNumber string `json:"blockNumber"`
	TimeStamp   string `json:"timeStamp"` // unix seconds
	IsError     string `json:"isError"`
}

type etherscanTokenTxResponse struct {
	Status string             `json:"status"`
	Result []etherscanTokenTx `json:"result"`
}

type etherscanTokenTx struct {
	Hash            string `json:"hash"`
	To              string `json:"to"`
	ContractAddress string `json:"contractAddress"`
	Value           string `json:"value"` // raw token units, decimal string
	TokenSymbol     string `json:"tokenSymbol"`
	TokenDecimal    string `json:"tokenDecimal"`
	BlockNumber     string `json:"blockNumber"`
	TimeStamp       string `json:"timeStamp"` // unix seconds
}

func (c *etherscanClient) baseURL() string {
	if c.apiURL != "" {
		return c.apiURL
	}
	return "https://api.etherscan.io/v2/api"
}

func (c *etherscanClient) ListIncomingTransactions(ctx context.Context, address string) ([]ChainTransaction, error) {
	var out []ChainTransaction

	nativeSymbol := "ETH"
	if c.chain == wallet.BSC {
		nativeSymbol = "BNB"
	}

	nativeURL := fmt.Sprintf("%s?chainid=%d&module=account&action=txlist&address=%s&sort=desc&apikey=%s",
		c.baseURL(), etherscanChainID[c.chain], address, c.apiKey)
	var nativeResp etherscanTxListResponse
	if err := c.getJSON(ctx, nativeURL, &nativeResp); err != nil {
		return nil, err
	}
	for _, tx := range nativeResp.Result {
		if !strings.EqualFold(tx.To, address) || tx.IsError != "0" {
			continue
		}
		amount, blockHeight, err := parseWeiAndBlock(tx.Value, tx.BlockNumber, 18)
		if err != nil {
			return nil, err
		}
		blockTime, err := parseUnixSeconds(tx.TimeStamp)
		if err != nil {
			return nil, err
		}
		out = append(out, ChainTransaction{TxID: tx.Hash, CryptoAsset: nativeSymbol, Amount: amount, Confirmed: true, BlockHeight: blockHeight, BlockTime: blockTime})
	}

	contract, ok := usdtContractAddress[c.chain]
	if ok {
		tokenURL := fmt.Sprintf("%s?chainid=%d&module=account&action=tokentx&address=%s&contractaddress=%s&sort=desc&apikey=%s",
			c.baseURL(), etherscanChainID[c.chain], address, contract, c.apiKey)
		var tokenResp etherscanTokenTxResponse
		if err := c.getJSON(ctx, tokenURL, &tokenResp); err != nil {
			return nil, err
		}
		for _, tx := range tokenResp.Result {
			if !strings.EqualFold(tx.To, address) {
				continue
			}
			decimals, err := strconv.Atoi(tx.TokenDecimal)
			if err != nil {
				return nil, fmt.Errorf("treasury: parse token decimals %q: %w", tx.TokenDecimal, err)
			}
			amount, blockHeight, err := parseWeiAndBlock(tx.Value, tx.BlockNumber, int32(decimals))
			if err != nil {
				return nil, err
			}
			blockTime, err := parseUnixSeconds(tx.TimeStamp)
			if err != nil {
				return nil, err
			}
			out = append(out, ChainTransaction{TxID: tx.Hash, CryptoAsset: tx.TokenSymbol, Amount: amount, Confirmed: true, BlockHeight: blockHeight, BlockTime: blockTime})
		}
	}

	// Native transactions are only ever reported once confirmed by
	// Etherscan's indexer in practice for this system's polling cadence;
	// Confirmed is set true above since txlist/tokentx don't return
	// pending transactions the way a mempool feed would.
	return out, nil
}

// parseUnixSeconds parses an explorer's decimal unix-seconds string. An
// empty string yields the zero time (treated as unmined by the matcher).
func parseUnixSeconds(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	secs, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("treasury: parse timestamp %q: %w", v, err)
	}
	return unixSecondsOrZero(secs), nil
}

func unixSecondsOrZero(secs int64) time.Time {
	if secs <= 0 {
		return time.Time{}
	}
	return time.Unix(secs, 0).UTC()
}

func parseWeiAndBlock(valueStr, blockNumberStr string, decimals int32) (decimal.Decimal, int64, error) {
	raw, ok := new(big.Int).SetString(valueStr, 10)
	if !ok {
		return decimal.Decimal{}, 0, fmt.Errorf("treasury: parse value %q", valueStr)
	}
	amount := decimal.NewFromBigInt(raw, -decimals)
	blockHeight, err := strconv.ParseInt(blockNumberStr, 10, 64)
	if err != nil {
		return decimal.Decimal{}, 0, fmt.Errorf("treasury: parse block number %q: %w", blockNumberStr, err)
	}
	return amount, blockHeight, nil
}

func (c *etherscanClient) getJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("treasury: call etherscan: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("treasury: read etherscan response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("treasury: etherscan returned status %d: %s", resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("treasury: parse etherscan response: %s: %w", body, err)
	}
	return nil
}

// NonceAt returns address's next transaction count (nonce), for sweep.go
// to build an EVM sweep transaction.
func (c *etherscanClient) NonceAt(ctx context.Context, address string) (uint64, error) {
	url := fmt.Sprintf("%s?chainid=%d&module=proxy&action=eth_getTransactionCount&address=%s&tag=latest&apikey=%s",
		c.baseURL(), etherscanChainID[c.chain], address, c.apiKey)
	var resp struct {
		Result string `json:"result"`
	}
	if err := c.getJSON(ctx, url, &resp); err != nil {
		return 0, err
	}
	nonce, err := strconv.ParseUint(strings.TrimPrefix(resp.Result, "0x"), 16, 64)
	if err != nil {
		return 0, fmt.Errorf("treasury: parse eth_getTransactionCount %q: %w", resp.Result, err)
	}
	return nonce, nil
}

// SuggestedGasPrice returns the network's current gas price (wei), used as
// a simple (non-EIP-1559-priority-fee-aware) basis for both
// maxFeePerGas/maxPriorityFeePerGas in sweep.go — adequate for this
// system's sweep transactions, which aren't latency-sensitive the way a
// user-facing transaction might be.
func (c *etherscanClient) SuggestedGasPrice(ctx context.Context) (decimal.Decimal, error) {
	url := fmt.Sprintf("%s?chainid=%d&module=proxy&action=eth_gasPrice&apikey=%s", c.baseURL(), etherscanChainID[c.chain], c.apiKey)
	var resp struct {
		Result string `json:"result"`
	}
	if err := c.getJSON(ctx, url, &resp); err != nil {
		return decimal.Decimal{}, err
	}
	wei, ok := new(big.Int).SetString(strings.TrimPrefix(resp.Result, "0x"), 16)
	if !ok {
		return decimal.Decimal{}, fmt.Errorf("treasury: parse eth_gasPrice %q", resp.Result)
	}
	return decimal.NewFromBigInt(wei, 0), nil
}

// NativeBalance returns address's native asset balance (ETH/BNB), for
// sweep.go's gas pre-funding check before a token sweep.
func (c *etherscanClient) NativeBalance(ctx context.Context, address string) (decimal.Decimal, error) {
	url := fmt.Sprintf("%s?chainid=%d&module=account&action=balance&address=%s&tag=latest&apikey=%s",
		c.baseURL(), etherscanChainID[c.chain], address, c.apiKey)
	var resp struct {
		Result string `json:"result"` // decimal string, wei
	}
	if err := c.getJSON(ctx, url, &resp); err != nil {
		return decimal.Decimal{}, err
	}
	wei, ok := new(big.Int).SetString(resp.Result, 10)
	if !ok {
		return decimal.Decimal{}, fmt.Errorf("treasury: parse native balance %q", resp.Result)
	}
	return decimal.NewFromBigInt(wei, -18), nil
}

func (c *etherscanClient) TipHeight(ctx context.Context) (int64, error) {
	url := fmt.Sprintf("%s?chainid=%d&module=proxy&action=eth_blockNumber&apikey=%s", c.baseURL(), etherscanChainID[c.chain], c.apiKey)
	var resp struct {
		Result string `json:"result"`
	}
	if err := c.getJSON(ctx, url, &resp); err != nil {
		return 0, err
	}
	hexStr := strings.TrimPrefix(resp.Result, "0x")
	height, err := strconv.ParseInt(hexStr, 16, 64)
	if err != nil {
		return 0, fmt.Errorf("treasury: parse eth_blockNumber %q: %w", resp.Result, err)
	}
	return height, nil
}

// --- Tron: TronGrid REST API (separate from wallet.TronClient's gRPC
// connection, which is used only for signing/broadcasting sweeps) ---

type tronGridWatcherClient struct {
	apiURL string // defaults to https://api.trongrid.io if empty
	apiKey string
	client *http.Client
}

func (c *tronGridWatcherClient) baseURL() string {
	if c.apiURL != "" {
		return c.apiURL
	}
	return "https://api.trongrid.io"
}

type tronGridTRC20Response struct {
	Data []struct {
		TransactionID string `json:"transaction_id"`
		To            string `json:"to"`
		Value         string `json:"value"` // raw token units, decimal string
		TokenInfo     struct {
			Symbol   string `json:"symbol"`
			Decimals int    `json:"decimals"`
		} `json:"token_info"`
		BlockTimestamp int64 `json:"block_timestamp"`
	} `json:"data"`
}

// ListIncomingTransactions covers USDT-TRC20 transfers, whose response
// shape was confirmed against TronGrid's live public API. Native TRX
// transfer parsing (raw_data.contract[].type == "TransferContract") is not
// implemented here yet — TronGrid's native /transactions endpoint requires
// decoding protobuf-adjacent hex fields this package didn't need to solve
// for USDT-TRC20 (the launch corridor's Tron asset), and doing it
// correctly deserves its own dedicated pass rather than a guessed shape in
// this one. TODO: add native TRX deposit detection.
func (c *tronGridWatcherClient) ListIncomingTransactions(ctx context.Context, address string) ([]ChainTransaction, error) {
	contract := usdtContractAddress[wallet.Tron]
	url := fmt.Sprintf("%s/v1/accounts/%s/transactions/trc20?contract_address=%s&limit=200", c.baseURL(), address, contract)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if c.apiKey != "" {
		req.Header.Set("TRON-PRO-API-KEY", c.apiKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("treasury: call trongrid: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("treasury: read trongrid response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("treasury: trongrid returned status %d: %s", resp.StatusCode, body)
	}

	var parsed tronGridTRC20Response
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("treasury: parse trongrid response: %s: %w", body, err)
	}

	var out []ChainTransaction
	for _, tx := range parsed.Data {
		if tx.To != address {
			continue
		}
		raw, ok := new(big.Int).SetString(tx.Value, 10)
		if !ok {
			return nil, fmt.Errorf("treasury: parse trc20 value %q", tx.Value)
		}
		amount := decimal.NewFromBigInt(raw, -int32(tx.TokenInfo.Decimals))
		out = append(out, ChainTransaction{
			TxID:        tx.TransactionID,
			CryptoAsset: tx.TokenInfo.Symbol,
			Amount:      amount,
			Confirmed:   true, // TronGrid's confirmed-transactions index only lists finalized txs
			BlockHeight: 0,    // not returned by this endpoint; Tron's ~3s block time and this system's min-confirmation policy mean this is a known gap — TODO alongside native TRX support
			BlockTime:   unixMillisOrZero(tx.BlockTimestamp),
		})
	}
	return out, nil
}

func unixMillisOrZero(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// NativeBalance returns address's TRX balance, for sweep.go's gas
// pre-funding check before a TRC20 sweep.
func (c *tronGridWatcherClient) NativeBalance(ctx context.Context, address string) (decimal.Decimal, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL()+"/v1/accounts/"+address, nil)
	if err != nil {
		return decimal.Decimal{}, err
	}
	if c.apiKey != "" {
		req.Header.Set("TRON-PRO-API-KEY", c.apiKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return decimal.Decimal{}, fmt.Errorf("treasury: call trongrid account: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return decimal.Decimal{}, err
	}
	var parsed struct {
		Data []struct {
			Balance int64 `json:"balance"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return decimal.Decimal{}, fmt.Errorf("treasury: parse trongrid account response: %s: %w", body, err)
	}
	if len(parsed.Data) == 0 {
		return decimal.Zero, nil // account never seen on-chain yet — zero balance
	}
	return decimal.New(parsed.Data[0].Balance, -6), nil
}

func (c *tronGridWatcherClient) TipHeight(ctx context.Context) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL()+"/wallet/getnowblock", nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("treasury: call trongrid getnowblock: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err
	}
	var parsed struct {
		BlockHeader struct {
			RawData struct {
				Number int64 `json:"number"`
			} `json:"raw_data"`
		} `json:"block_header"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return 0, fmt.Errorf("treasury: parse trongrid getnowblock response: %s: %w", body, err)
	}
	return parsed.BlockHeader.RawData.Number, nil
}
