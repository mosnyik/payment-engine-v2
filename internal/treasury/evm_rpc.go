package treasury

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// evmSweepAPI is what an EVM sweep needs from the chain: balances, gas
// price, nonce, broadcast and receipts. evmRPCClient implements it over
// JSON-RPC (ETHEREUM_RPC_URL / BSC_RPC_URL), the way v1's ethers-based
// sweeper does, so the same node URL (Alchemy, Infura, a public RPC...)
// serves both deployments.
type evmSweepAPI interface {
	SuggestedGasPrice(ctx context.Context) (decimal.Decimal, error) // wei
	NativeBalance(ctx context.Context, address string) (decimal.Decimal, error)
	TokenBalance(ctx context.Context, contract, address string) (*big.Int, error)
	NonceAt(ctx context.Context, address string) (uint64, error)
	SendRawTransaction(ctx context.Context, rawTx []byte) (string, error)
	TransactionReceipt(ctx context.Context, txHash string) (*evmReceipt, error)
	TransactionKnown(ctx context.Context, txHash string) (bool, error)
}

type evmReceipt struct {
	Status      string `json:"status"`
	BlockNumber string `json:"blockNumber"`
}

// evmRPCClient is a minimal Ethereum JSON-RPC client. The URL may carry the
// provider's key (Alchemy puts it in the path), so no error from here
// includes the URL.
type evmRPCClient struct {
	url    string
	chain  wallet.Chain
	client *http.Client
	nextID atomic.Int64
}

func newEVMRPCClient(rpcURL string, chain wallet.Chain, client *http.Client) *evmRPCClient {
	return &evmRPCClient{url: rpcURL, chain: chain, client: client}
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// call runs one JSON-RPC method and decodes its result into out. A null
// result leaves out untouched and reports found=false.
func (c *evmRPCClient) call(ctx context.Context, method string, params []any, out any) (found bool, err error) {
	if params == nil {
		params = []any{}
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.nextID.Add(1), "method": method, "params": params})
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("treasury: %s rpc %s: build request", c.chain, method)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		// *url.Error prints the URL — keep only the cause.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return false, fmt.Errorf("treasury: %s rpc %s: %w", c.chain, method, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return false, fmt.Errorf("treasury: %s rpc %s: read response: %w", c.chain, method, err)
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("treasury: %s rpc %s: HTTP %d: %s", c.chain, method, resp.StatusCode, truncateBody(raw))
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *rpcError       `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return false, fmt.Errorf("treasury: %s rpc %s: parse response: %s", c.chain, method, truncateBody(raw))
	}
	if envelope.Error != nil {
		return false, fmt.Errorf("treasury: %s rpc %s: %s (code %d)", c.chain, method, envelope.Error.Message, envelope.Error.Code)
	}
	if len(envelope.Result) == 0 || string(envelope.Result) == "null" {
		return false, nil
	}
	if out != nil {
		if err := json.Unmarshal(envelope.Result, out); err != nil {
			return false, fmt.Errorf("treasury: %s rpc %s: unexpected result %s", c.chain, method, truncateBody(envelope.Result))
		}
	}
	return true, nil
}

// quantity calls a method whose result is a hex QUANTITY ("0x1a").
func (c *evmRPCClient) quantity(ctx context.Context, method string, params ...any) (*big.Int, error) {
	var s string
	found, err := c.call(ctx, method, params, &s)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("treasury: %s rpc %s: empty result", c.chain, method)
	}
	n, ok := parseHexQuantity(s)
	if !ok {
		return nil, fmt.Errorf("treasury: %s rpc %s: bad quantity %q", c.chain, method, s)
	}
	return n, nil
}

// ChainID returns eth_chainId — CheckRPC compares it with the chain this
// client is configured for.
func (c *evmRPCClient) ChainID(ctx context.Context) (int64, error) {
	n, err := c.quantity(ctx, "eth_chainId")
	if err != nil {
		return 0, err
	}
	return n.Int64(), nil
}

// SuggestedGasPrice returns eth_gasPrice in wei, used for both
// maxFeePerGas and maxPriorityFeePerGas — sweeps aren't latency-sensitive.
func (c *evmRPCClient) SuggestedGasPrice(ctx context.Context) (decimal.Decimal, error) {
	n, err := c.quantity(ctx, "eth_gasPrice")
	if err != nil {
		return decimal.Decimal{}, err
	}
	return decimal.NewFromBigInt(n, 0), nil
}

// NativeBalance returns address's ETH/BNB balance in whole coins.
func (c *evmRPCClient) NativeBalance(ctx context.Context, address string) (decimal.Decimal, error) {
	n, err := c.quantity(ctx, "eth_getBalance", address, "latest")
	if err != nil {
		return decimal.Decimal{}, err
	}
	return decimal.NewFromBigInt(n, -18), nil
}

// erc20BalanceOf is the balanceOf(address) selector.
const erc20BalanceOf = "70a08231"

// TokenBalance returns address's balance of an ERC20/BEP20 contract in the
// token's smallest unit, via eth_call balanceOf.
func (c *evmRPCClient) TokenBalance(ctx context.Context, contract, address string) (*big.Int, error) {
	var addr [20]byte
	if err := hexAddressInto(address, &addr); err != nil {
		return nil, err
	}
	data := "0x" + erc20BalanceOf + strings.Repeat("0", 24) + hex.EncodeToString(addr[:])
	var s string
	found, err := c.call(ctx, "eth_call", []any{map[string]string{"to": contract, "data": data}, "latest"}, &s)
	if err != nil {
		return nil, err
	}
	if !found || s == "0x" {
		return new(big.Int), nil
	}
	n, ok := parseHexQuantity(s)
	if !ok {
		return nil, fmt.Errorf("treasury: %s rpc eth_call balanceOf: bad result %q", c.chain, s)
	}
	return n, nil
}

// NonceAt returns address's next nonce, counting transactions still in the
// mempool (ethers' default when sending), so a sweep right after a gas
// top-up from the same wallet doesn't reuse a nonce.
func (c *evmRPCClient) NonceAt(ctx context.Context, address string) (uint64, error) {
	n, err := c.quantity(ctx, "eth_getTransactionCount", address, "pending")
	if err != nil {
		return 0, err
	}
	if !n.IsUint64() {
		return 0, fmt.Errorf("treasury: %s rpc eth_getTransactionCount: nonce out of range", c.chain)
	}
	return n.Uint64(), nil
}

// SendRawTransaction broadcasts a signed transaction and returns its hash.
func (c *evmRPCClient) SendRawTransaction(ctx context.Context, rawTx []byte) (string, error) {
	var txHash string
	found, err := c.call(ctx, "eth_sendRawTransaction", []any{"0x" + hex.EncodeToString(rawTx)}, &txHash)
	if err != nil {
		return "", fmt.Errorf("treasury: %s rejected the transaction: %w", c.chain, err)
	}
	if !found || !strings.HasPrefix(txHash, "0x") {
		return "", fmt.Errorf("treasury: %s rejected the transaction: no hash returned", c.chain)
	}
	return txHash, nil
}

// TransactionReceipt returns txHash's receipt, or nil while it has none.
func (c *evmRPCClient) TransactionReceipt(ctx context.Context, txHash string) (*evmReceipt, error) {
	var r evmReceipt
	found, err := c.call(ctx, "eth_getTransactionReceipt", []any{txHash}, &r)
	if err != nil || !found {
		return nil, err
	}
	return &r, nil
}

// TransactionKnown reports whether the node knows txHash at all (pending
// or mined).
func (c *evmRPCClient) TransactionKnown(ctx context.Context, txHash string) (bool, error) {
	var tx map[string]any
	return c.call(ctx, "eth_getTransactionByHash", []any{txHash}, &tx)
}

func parseHexQuantity(s string) (*big.Int, bool) {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	if s == "" {
		return new(big.Int), true
	}
	return new(big.Int).SetString(s, 16)
}

func truncateBody(b []byte) string {
	const max = 200
	if len(b) <= max {
		return string(b)
	}
	return string(b[:max]) + "…"
}
