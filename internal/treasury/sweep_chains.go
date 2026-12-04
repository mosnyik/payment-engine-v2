package treasury

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// The per-chain half of the sweeper: each sweepChain moves an address's
// whole on-chain balance of one asset (less the network fee) to the sweep
// destination, and reports what became of a transaction it sent. sweep.go
// owns the bookkeeping around it (one open sweep per reservation,
// confirmation, retries, alerts).

// sweepTxState is what the chain says about a transaction we sent.
type sweepTxState int

const (
	txNotFound  sweepTxState = iota // not seen (yet, or dropped)
	txPending                       // seen, not in a block yet
	txConfirmed                     // in a block, succeeded
	txFailed                        // in a block, reverted / failed
)

func (s sweepTxState) String() string {
	switch s {
	case txPending:
		return "pending"
	case txConfirmed:
		return "confirmed"
	case txFailed:
		return "failed"
	default:
		return "not found"
	}
}

// sweepRequest is one sweep's inputs. GasKey is the platform gas-funding
// wallet's key on this chain (nil for Bitcoin, which needs no gas).
type sweepRequest struct {
	Key         *btcec.PrivateKey
	GasKey      *btcec.PrivateKey
	Address     string
	Asset       string
	Destination string
}

// sweepOutcome: either the sweep went out (TxHash, Amount), or only a gas
// top-up did (GasTxHash, GasAmount) and the sweep waits for it to confirm.
// Balance is the address's on-chain balance of the asset the sweep took
// (Amount plus the network fee for native coins) — compared with the
// recorded deposits to spot payments we never recorded.
type sweepOutcome struct {
	TxHash    string
	Amount    decimal.Decimal
	Balance   decimal.Decimal
	GasTxHash string
	GasAmount decimal.Decimal
}

var (
	// errNothingToSweep: the address holds none of the asset on-chain.
	errNothingToSweep = errors.New("treasury: nothing to sweep: the address balance is zero")
	// errNotEconomical: the network fee would eat too much of the balance
	// (v1's rule: native sweeps need more than twice the fee).
	errNotEconomical = errors.New("treasury: sweep not economical: balance does not cover twice the network fee")
	// errGasWalletLow: the gas-funding wallet can't pay for a top-up.
	errGasWalletLow = errors.New("treasury: gas-funding wallet balance too low for the top-up")
)

type sweepChain interface {
	sweep(ctx context.Context, req sweepRequest) (sweepOutcome, error)
	txState(ctx context.Context, txHash string) (sweepTxState, error)
}

// --- Bitcoin ---

// btcFallbackFeeRate (sat/vB) is used when the explorer has no estimate —
// v1's fallback too.
const btcFallbackFeeRate = 10.0

type btcSweepChain struct {
	api    *blockstreamClient
	client *http.Client
}

// btcSweepVSize estimates a sweep's virtual size: P2WPKH inputs (68 vB),
// one output sized for the largest common destination type (P2TR, 43 vB),
// plus overhead. v1 used 31 vB for the output, which underpays for a
// taproot destination.
func btcSweepVSize(inputs int) int64 {
	return int64(math.Ceil(10.5 + 68*float64(inputs) + 43))
}

// btcSweepFee is the fee in sats for spending inputs at feeRate (sat/vB),
// never under the 1 sat/vB relay minimum.
func btcSweepFee(inputs int, feeRate float64) int64 {
	if feeRate < 1 {
		feeRate = 1
	}
	return int64(math.Ceil(float64(btcSweepVSize(inputs)) * feeRate))
}

// btcDustLimit is the smallest output Bitcoin Core relays.
const btcDustLimit = 546

func (c *btcSweepChain) feeRate(ctx context.Context) float64 {
	body, err := c.api.get(ctx, "/fee-estimates")
	if err != nil {
		return btcFallbackFeeRate
	}
	var estimates map[string]float64
	if json.Unmarshal(body, &estimates) != nil {
		return btcFallbackFeeRate
	}
	// 3-block target, as v1.
	for _, target := range []string{"3", "6"} {
		if r, ok := estimates[target]; ok && r > 0 {
			return r
		}
	}
	return btcFallbackFeeRate
}

func (c *btcSweepChain) sweep(ctx context.Context, req sweepRequest) (sweepOutcome, error) {
	utxos, err := c.api.ListUTXOs(ctx, req.Address)
	if err != nil {
		return sweepOutcome{}, err
	}
	var total int64
	for _, u := range utxos {
		total += u.AmountSats
	}
	if total == 0 {
		return sweepOutcome{}, errNothingToSweep
	}
	fee := btcSweepFee(len(utxos), c.feeRate(ctx))
	if total <= 2*fee || total-fee < btcDustLimit {
		return sweepOutcome{}, fmt.Errorf("%w (%d sats, fee %d sats)", errNotEconomical, total, fee)
	}
	rawTxHex, _, err := wallet.BuildAndSignBTCSweep(req.Key, utxos, req.Destination, fee)
	if err != nil {
		return sweepOutcome{}, err
	}
	txID, err := wallet.BroadcastBTCTransaction(ctx, c.client, c.api.apiURL, rawTxHex)
	if err != nil {
		return sweepOutcome{}, err
	}
	return sweepOutcome{TxHash: strings.TrimSpace(txID), Amount: decimal.New(total-fee, -8), Balance: decimal.New(total, -8)}, nil
}

func (c *btcSweepChain) txState(ctx context.Context, txHash string) (sweepTxState, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.api.apiURL+"/tx/"+txHash+"/status", nil)
	if err != nil {
		return txNotFound, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return txNotFound, fmt.Errorf("treasury: blockstream tx status: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode == http.StatusBadRequest && bytes.Contains(body, []byte("not found"))) {
		return txNotFound, nil
	}
	if resp.StatusCode != http.StatusOK {
		return txNotFound, fmt.Errorf("treasury: blockstream tx status returned %d: %s", resp.StatusCode, body)
	}
	var status struct {
		Confirmed bool `json:"confirmed"`
	}
	if err := json.Unmarshal(body, &status); err != nil {
		return txNotFound, fmt.Errorf("treasury: parse blockstream tx status: %w", err)
	}
	if status.Confirmed {
		return txConfirmed, nil
	}
	return txPending, nil
}

// --- Ethereum / BSC (Etherscan V2 API) ---

const (
	evmNativeTransferGas = 21000
	evmTokenTransferGas  = 80000 // ERC20 transfer() with headroom
)

// usdtDecimals: Tether is 6 decimals on Ethereum and Tron, but BSC's
// Binance-Peg USDT (0x55d3…) has 18.
var usdtDecimals = map[wallet.Chain]int32{
	wallet.Ethereum: 6,
	wallet.BSC:      18,
	wallet.Tron:     6,
}

// gasTopUpAmount is the native balance a token-holding deposit address is
// topped up to (from the gas-funding wallet, see
// wallet.Seed.DeriveGasFundingPrivateKey) before a token sweep — at least
// this, or twice the current fee if that is more.
var gasTopUpAmount = map[wallet.Chain]decimal.Decimal{
	wallet.Ethereum: decimal.NewFromFloat(0.005),
	wallet.BSC:      decimal.NewFromFloat(0.01),
	wallet.Tron:     decimal.NewFromInt(20),
}

type evmSweepChain struct {
	api *etherscanClient
}

// evmNativeSweepAmount is what a native sweep sends: the balance minus the
// most the transfer can cost (21000 gas at maxFeePerGas). ok is false when
// the balance doesn't cover twice that fee.
func evmNativeSweepAmount(balanceWei, gasPriceWei *big.Int) (amount *big.Int, ok bool) {
	fee := new(big.Int).Mul(gasPriceWei, big.NewInt(evmNativeTransferGas))
	if balanceWei.Cmp(new(big.Int).Mul(fee, big.NewInt(2))) <= 0 {
		return nil, false
	}
	return new(big.Int).Sub(balanceWei, fee), true
}

func (c *evmSweepChain) sweep(ctx context.Context, req sweepRequest) (sweepOutcome, error) {
	gasPrice, err := c.api.SuggestedGasPrice(ctx)
	if err != nil {
		return sweepOutcome{}, err
	}
	balance, err := c.api.NativeBalance(ctx, req.Address)
	if err != nil {
		return sweepOutcome{}, err
	}
	balanceWei := balance.Shift(18).BigInt()

	if !isStableAsset(req.Asset) {
		if balanceWei.Sign() == 0 {
			return sweepOutcome{}, errNothingToSweep
		}
		amount, ok := evmNativeSweepAmount(balanceWei, gasPrice.BigInt())
		if !ok {
			return sweepOutcome{}, fmt.Errorf("%w (balance %s)", errNotEconomical, balance)
		}
		txHash, err := c.sendNative(ctx, req.Key, req.Destination, amount, gasPrice.BigInt())
		if err != nil {
			return sweepOutcome{}, err
		}
		return sweepOutcome{TxHash: txHash, Amount: decimal.NewFromBigInt(amount, -18), Balance: balance}, nil
	}

	contract, ok := usdtContractAddress[c.api.chain]
	if !ok {
		return sweepOutcome{}, fmt.Errorf("treasury: no usdt contract configured for %s", c.api.chain)
	}
	tokenRaw, err := c.api.TokenBalance(ctx, contract, req.Address)
	if err != nil {
		return sweepOutcome{}, err
	}
	if tokenRaw.Sign() == 0 {
		return sweepOutcome{}, errNothingToSweep
	}

	// Gas first: the token transfer is paid in the native coin.
	need := new(big.Int).Mul(gasPrice.BigInt(), big.NewInt(evmTokenTransferGas))
	if balanceWei.Cmp(need) < 0 {
		target := decimal.Max(gasTopUpAmount[c.api.chain], decimal.NewFromBigInt(need, -18).Mul(decimal.NewFromInt(2)))
		topUp := target.Shift(18).BigInt()
		topUp.Sub(topUp, balanceWei)
		gasTx, err := c.topUp(ctx, req.GasKey, req.Address, topUp, gasPrice.BigInt())
		if err != nil {
			return sweepOutcome{}, err
		}
		return sweepOutcome{GasTxHash: gasTx, GasAmount: decimal.NewFromBigInt(topUp, -18)}, nil
	}

	txHash, err := c.sendToken(ctx, req.Key, contract, req.Destination, tokenRaw, gasPrice.BigInt())
	if err != nil {
		return sweepOutcome{}, err
	}
	tokenAmount := decimal.NewFromBigInt(tokenRaw, -usdtDecimals[c.api.chain])
	return sweepOutcome{TxHash: txHash, Amount: tokenAmount, Balance: tokenAmount}, nil
}

func (c *evmSweepChain) topUp(ctx context.Context, gasKey *btcec.PrivateKey, to string, amountWei, gasPriceWei *big.Int) (string, error) {
	if gasKey == nil {
		return "", fmt.Errorf("treasury: no gas-funding key for %s", c.api.chain)
	}
	gasAddr, err := wallet.DeriveAddressFromKey(gasKey, c.api.chain)
	if err != nil {
		return "", err
	}
	gasBalance, err := c.api.NativeBalance(ctx, gasAddr)
	if err != nil {
		return "", err
	}
	cost := new(big.Int).Add(amountWei, new(big.Int).Mul(gasPriceWei, big.NewInt(evmNativeTransferGas)))
	if gasBalance.Shift(18).BigInt().Cmp(cost) < 0 {
		return "", fmt.Errorf("%w: %s %s holds %s, needs %s", errGasWalletLow, c.api.chain, gasAddr, gasBalance, decimal.NewFromBigInt(cost, -18))
	}
	return c.sendNative(ctx, gasKey, to, amountWei, gasPriceWei)
}

func (c *evmSweepChain) sendNative(ctx context.Context, priv *btcec.PrivateKey, to string, amountWei, gasPriceWei *big.Int) (string, error) {
	return c.send(ctx, priv, to, amountWei, nil, evmNativeTransferGas, gasPriceWei)
}

func (c *evmSweepChain) sendToken(ctx context.Context, priv *btcec.PrivateKey, contract, to string, amount, gasPriceWei *big.Int) (string, error) {
	var toAddr [20]byte
	if err := hexAddressInto(to, &toAddr); err != nil {
		return "", err
	}
	return c.send(ctx, priv, contract, big.NewInt(0), wallet.BuildERC20TransferData(toAddr, amount), evmTokenTransferGas, gasPriceWei)
}

func (c *evmSweepChain) send(ctx context.Context, priv *btcec.PrivateKey, to string, value *big.Int, data []byte, gasLimit uint64, gasPriceWei *big.Int) (string, error) {
	from, err := wallet.DeriveAddressFromKey(priv, c.api.chain)
	if err != nil {
		return "", err
	}
	nonce, err := c.api.NonceAt(ctx, from)
	if err != nil {
		return "", err
	}
	var toAddr [20]byte
	if err := hexAddressInto(to, &toAddr); err != nil {
		return "", err
	}
	rawTx, _, err := wallet.BuildAndSignEVMTx(priv, wallet.EVMTxParams{
		ChainID:              uint64(etherscanChainID[c.api.chain]),
		Nonce:                nonce,
		MaxPriorityFeePerGas: gasPriceWei,
		MaxFeePerGas:         gasPriceWei,
		GasLimit:             gasLimit,
		To:                   toAddr,
		Value:                value,
		Data:                 data,
	})
	if err != nil {
		return "", err
	}
	return c.api.SendRawTransaction(ctx, rawTx)
}

func (c *evmSweepChain) txState(ctx context.Context, txHash string) (sweepTxState, error) {
	receipt, err := c.api.TransactionReceipt(ctx, txHash)
	if err != nil {
		return txNotFound, err
	}
	if receipt != nil && receipt.BlockNumber != "" {
		if receipt.Status == "0x1" {
			return txConfirmed, nil
		}
		return txFailed, nil
	}
	known, err := c.api.TransactionKnown(ctx, txHash)
	if err != nil {
		return txNotFound, err
	}
	if known {
		return txPending, nil
	}
	return txNotFound, nil
}

// SendRawTransaction broadcasts a signed transaction through Etherscan's
// proxy module (the API the rest of this client uses; it doesn't accept
// JSON-RPC POSTs).
func (c *etherscanClient) SendRawTransaction(ctx context.Context, rawTx []byte) (string, error) {
	form := url.Values{
		"chainid": {strconv.Itoa(etherscanChainID[c.chain])},
		"module":  {"proxy"},
		"action":  {"eth_sendRawTransaction"},
		"hex":     {"0x" + hex.EncodeToString(rawTx)},
		"apikey":  {c.apiKey},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("treasury: etherscan send raw transaction: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("treasury: etherscan send raw transaction returned %d: %s", resp.StatusCode, body)
	}
	var parsed struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("treasury: parse etherscan send response: %s: %w", body, err)
	}
	if parsed.Error != nil {
		return "", fmt.Errorf("treasury: %s rejected the transaction: %s", c.chain, parsed.Error.Message)
	}
	var txHash string
	if err := json.Unmarshal(parsed.Result, &txHash); err != nil || !strings.HasPrefix(txHash, "0x") {
		return "", fmt.Errorf("treasury: %s rejected the transaction: %s", c.chain, body)
	}
	return txHash, nil
}

// TokenBalance returns address's balance of an ERC20/BEP20 contract in the
// token's smallest unit.
func (c *etherscanClient) TokenBalance(ctx context.Context, contract, address string) (*big.Int, error) {
	u := fmt.Sprintf("%s?chainid=%d&module=account&action=tokenbalance&contractaddress=%s&address=%s&tag=latest&apikey=%s",
		c.baseURL(), etherscanChainID[c.chain], contract, address, c.apiKey)
	var resp struct {
		Status string `json:"status"`
		Result string `json:"result"`
	}
	if err := c.getJSON(ctx, u, &resp); err != nil {
		return nil, err
	}
	n, ok := new(big.Int).SetString(resp.Result, 10)
	if !ok {
		return nil, fmt.Errorf("treasury: parse token balance %q", resp.Result)
	}
	return n, nil
}

type evmReceipt struct {
	Status      string `json:"status"`
	BlockNumber string `json:"blockNumber"`
}

// TransactionReceipt returns txHash's receipt, or nil while it has none.
func (c *etherscanClient) TransactionReceipt(ctx context.Context, txHash string) (*evmReceipt, error) {
	u := fmt.Sprintf("%s?chainid=%d&module=proxy&action=eth_getTransactionReceipt&txhash=%s&apikey=%s",
		c.baseURL(), etherscanChainID[c.chain], txHash, c.apiKey)
	var resp struct {
		Result json.RawMessage `json:"result"`
	}
	if err := c.getJSON(ctx, u, &resp); err != nil {
		return nil, err
	}
	if len(resp.Result) == 0 || string(resp.Result) == "null" {
		return nil, nil
	}
	var r evmReceipt
	if err := json.Unmarshal(resp.Result, &r); err != nil {
		return nil, fmt.Errorf("treasury: parse receipt %s: %w", resp.Result, err)
	}
	return &r, nil
}

// TransactionKnown reports whether the node knows txHash at all (pending
// or mined).
func (c *etherscanClient) TransactionKnown(ctx context.Context, txHash string) (bool, error) {
	u := fmt.Sprintf("%s?chainid=%d&module=proxy&action=eth_getTransactionByHash&txhash=%s&apikey=%s",
		c.baseURL(), etherscanChainID[c.chain], txHash, c.apiKey)
	var resp struct {
		Result json.RawMessage `json:"result"`
	}
	if err := c.getJSON(ctx, u, &resp); err != nil {
		return false, err
	}
	return len(resp.Result) > 0 && string(resp.Result) != "null" && resp.Result[0] == '{', nil
}

// --- Tron (TronGrid REST for reads, gRPC for signing/broadcast) ---

// tronSender is the gRPC half — *wallet.TronClient.
type tronSender interface {
	SweepTRX(ctx context.Context, priv *btcec.PrivateKey, toAddress string, amountSun int64) (string, error)
	SweepTRC20(ctx context.Context, priv *btcec.PrivateKey, toAddress, contractAddress string, amount *big.Int, feeLimitSun int64) (string, error)
}

const (
	// tronTransferBandwidth: bytes of bandwidth a TRX transfer uses (~270),
	// rounded up.
	tronTransferBandwidth = 300
	// tronBandwidthBurnSun: with no bandwidth left, each byte burns 1000 sun.
	tronBandwidthBurnSun = 1000
	// tronActivationSun: sending TRX to an account that doesn't exist yet
	// burns 1 TRX to create it, plus 0.1 TRX.
	tronActivationSun = 1_100_000
	// tronTRC20FeeLimitSun caps what a USDT transfer may burn (no energy
	// rental — the plain-fee fallback, see wallet.TronClient).
	tronTRC20FeeLimitSun = 100_000_000
)

type tronSweepChain struct {
	api    *tronGridWatcherClient
	sender tronSender
}

type tronAccount struct {
	Exists     bool
	BalanceSun int64
	TRC20      map[string]string // contract -> raw balance
}

// tronNativeSweepAmount is what a TRX sweep sends: balance minus the
// bandwidth burn (none while free bandwidth lasts) and, for a destination
// that doesn't exist yet, its activation. ok is false when nothing worth
// sending is left (v1's twice-the-fee rule).
func tronNativeSweepAmount(balanceSun, freeBandwidth int64, destinationExists bool) (amountSun int64, ok bool) {
	var fee int64
	if freeBandwidth < tronTransferBandwidth {
		fee += tronTransferBandwidth * tronBandwidthBurnSun
	}
	if !destinationExists {
		fee += tronActivationSun
	}
	if balanceSun <= 0 || balanceSun <= 2*fee {
		return 0, false
	}
	return balanceSun - fee, true
}

func (c *tronSweepChain) sweep(ctx context.Context, req sweepRequest) (sweepOutcome, error) {
	if c.sender == nil {
		return sweepOutcome{}, fmt.Errorf("treasury: tron signing client not configured (TRON_GRPC_ENDPOINT)")
	}
	acct, err := c.api.account(ctx, req.Address)
	if err != nil {
		return sweepOutcome{}, err
	}

	if !isStableAsset(req.Asset) {
		if acct.BalanceSun == 0 {
			return sweepOutcome{}, errNothingToSweep
		}
		bandwidth, err := c.api.freeBandwidth(ctx, req.Address)
		if err != nil {
			return sweepOutcome{}, err
		}
		dest, err := c.api.account(ctx, req.Destination)
		if err != nil {
			return sweepOutcome{}, err
		}
		amount, ok := tronNativeSweepAmount(acct.BalanceSun, bandwidth, dest.Exists)
		if !ok {
			return sweepOutcome{}, fmt.Errorf("%w (balance %s TRX)", errNotEconomical, decimal.New(acct.BalanceSun, -6))
		}
		txID, err := c.sender.SweepTRX(ctx, req.Key, req.Destination, amount)
		if err != nil {
			return sweepOutcome{}, err
		}
		return sweepOutcome{TxHash: txID, Amount: decimal.New(amount, -6), Balance: decimal.New(acct.BalanceSun, -6)}, nil
	}

	contract := usdtContractAddress[wallet.Tron]
	raw, ok := new(big.Int).SetString(acct.TRC20[contract], 10)
	if !ok || raw.Sign() == 0 {
		return sweepOutcome{}, errNothingToSweep
	}
	target := gasTopUpAmount[wallet.Tron].Shift(6).IntPart()
	if acct.BalanceSun < target {
		if req.GasKey == nil {
			return sweepOutcome{}, fmt.Errorf("treasury: no gas-funding key for tron")
		}
		gasAddr, err := wallet.DeriveAddressFromKey(req.GasKey, wallet.Tron)
		if err != nil {
			return sweepOutcome{}, err
		}
		gasAcct, err := c.api.account(ctx, gasAddr)
		if err != nil {
			return sweepOutcome{}, err
		}
		topUp := target - acct.BalanceSun
		// Room for the top-up's own bandwidth burn and, for a deposit
		// address that has never held TRX, its activation.
		if gasAcct.BalanceSun < topUp+tronTransferBandwidth*tronBandwidthBurnSun+tronActivationSun {
			return sweepOutcome{}, fmt.Errorf("%w: tron %s holds %s TRX, needs about %s", errGasWalletLow, gasAddr,
				decimal.New(gasAcct.BalanceSun, -6), decimal.New(topUp+tronTransferBandwidth*tronBandwidthBurnSun+tronActivationSun, -6))
		}
		gasTx, err := c.sender.SweepTRX(ctx, req.GasKey, req.Address, topUp)
		if err != nil {
			return sweepOutcome{}, fmt.Errorf("treasury: gas top-up: %w", err)
		}
		return sweepOutcome{GasTxHash: gasTx, GasAmount: decimal.New(topUp, -6)}, nil
	}
	txID, err := c.sender.SweepTRC20(ctx, req.Key, req.Destination, contract, raw, tronTRC20FeeLimitSun)
	if err != nil {
		return sweepOutcome{}, err
	}
	tokenAmount := decimal.NewFromBigInt(raw, -usdtDecimals[wallet.Tron])
	return sweepOutcome{TxHash: txID, Amount: tokenAmount, Balance: tokenAmount}, nil
}

func (c *tronSweepChain) txState(ctx context.Context, txHash string) (sweepTxState, error) {
	var info struct {
		ID          string `json:"id"`
		BlockNumber int64  `json:"blockNumber"`
		Result      string `json:"result"`
		Receipt     struct {
			Result string `json:"result"`
		} `json:"receipt"`
	}
	if err := c.api.post(ctx, "/wallet/gettransactioninfobyid", map[string]any{"value": txHash}, &info); err != nil {
		return txNotFound, err
	}
	if info.ID != "" && info.BlockNumber > 0 {
		if info.Result == "FAILED" || (info.Receipt.Result != "" && info.Receipt.Result != "SUCCESS") {
			return txFailed, nil
		}
		return txConfirmed, nil
	}
	var tx struct {
		TxID string `json:"txID"`
	}
	if err := c.api.post(ctx, "/wallet/gettransactionbyid", map[string]any{"value": txHash}, &tx); err != nil {
		return txNotFound, err
	}
	if tx.TxID != "" {
		return txPending, nil
	}
	return txNotFound, nil
}

// account reads a Tron account's TRX and TRC20 balances. An address that
// has never been activated comes back with Exists false.
func (c *tronGridWatcherClient) account(ctx context.Context, address string) (tronAccount, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL()+"/v1/accounts/"+address, nil)
	if err != nil {
		return tronAccount{}, err
	}
	if c.apiKey != "" {
		req.Header.Set("TRON-PRO-API-KEY", c.apiKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return tronAccount{}, fmt.Errorf("treasury: call trongrid account: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return tronAccount{}, fmt.Errorf("treasury: trongrid account returned %d: %s", resp.StatusCode, body)
	}
	var parsed struct {
		Data []struct {
			Balance int64               `json:"balance"`
			TRC20   []map[string]string `json:"trc20"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return tronAccount{}, fmt.Errorf("treasury: parse trongrid account response: %s: %w", body, err)
	}
	out := tronAccount{TRC20: map[string]string{}}
	if len(parsed.Data) == 0 {
		return out, nil
	}
	out.Exists = true
	out.BalanceSun = parsed.Data[0].Balance
	for _, entry := range parsed.Data[0].TRC20 {
		for contract, bal := range entry {
			out.TRC20[contract] = bal
		}
	}
	return out, nil
}

// freeBandwidth is the bandwidth address can still use today without
// burning TRX (the daily free allowance plus any staked).
func (c *tronGridWatcherClient) freeBandwidth(ctx context.Context, address string) (int64, error) {
	var res struct {
		FreeNetLimit int64 `json:"freeNetLimit"`
		FreeNetUsed  int64 `json:"freeNetUsed"`
		NetLimit     int64 `json:"NetLimit"`
		NetUsed      int64 `json:"NetUsed"`
	}
	if err := c.post(ctx, "/wallet/getaccountresource", map[string]any{"address": address, "visible": true}, &res); err != nil {
		return 0, err
	}
	return max(res.FreeNetLimit-res.FreeNetUsed, 0) + max(res.NetLimit-res.NetUsed, 0), nil
}

func (c *tronGridWatcherClient) post(ctx context.Context, path string, payload, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL()+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("TRON-PRO-API-KEY", c.apiKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("treasury: call trongrid %s: %w", path, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("treasury: trongrid %s returned %d: %s", path, resp.StatusCode, respBody)
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("treasury: parse trongrid %s response: %s: %w", path, respBody, err)
	}
	return nil
}
