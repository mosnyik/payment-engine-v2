package treasury

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

func testSeed(t *testing.T) *wallet.Seed {
	t.Helper()
	seed, err := wallet.NewSeed(hdWalletTestMnemonic)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Cleanup(seed.Close)
	return seed
}

// fakeRPC is an EVM JSON-RPC node answering the calls the sweep makes.
// Balances are decimal wei per lower-cased address; sent records
// eth_sendRawTransaction payloads.
type fakeRPC struct {
	mu         sync.Mutex
	chainID    string // hex
	gasPrice   string // hex wei
	balances   map[string]string
	tokens     map[string]string
	receipts   map[string]string // tx -> raw JSON result
	knownTxs   map[string]bool
	sent       []string
	sendReply  string // raw JSON-RPC response for eth_sendRawTransaction
	nonceTags  []string
}

func (f *fakeRPC) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method != http.MethodPost {
			t.Errorf("rpc call must be POST, got %s", r.Method)
		}
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("bad rpc body: %v", err)
			return
		}
		str := func(i int) string {
			var v string
			_ = json.Unmarshal(req.Params[i], &v)
			return v
		}
		reply := func(result string) { fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result) }
		toHex := func(dec string) string {
			n, _ := new(big.Int).SetString(valueOr(dec, "0"), 10)
			return fmt.Sprintf("%q", "0x"+n.Text(16))
		}
		switch req.Method {
		case "eth_chainId":
			reply(fmt.Sprintf("%q", valueOr(f.chainID, "0x1")))
		case "eth_gasPrice":
			reply(fmt.Sprintf("%q", f.gasPrice))
		case "eth_getBalance":
			reply(toHex(f.balances[strings.ToLower(str(0))]))
		case "eth_call":
			var call struct{ Data string }
			_ = json.Unmarshal(req.Params[0], &call)
			if !strings.HasPrefix(call.Data, "0x70a08231") {
				t.Errorf("unexpected eth_call data %s", call.Data)
			}
			addr := "0x" + call.Data[len(call.Data)-40:]
			n, _ := new(big.Int).SetString(valueOr(f.tokens[strings.ToLower(addr)], "0"), 10)
			reply(fmt.Sprintf("%q", fmt.Sprintf("0x%064x", n)))
		case "eth_getTransactionCount":
			f.nonceTags = append(f.nonceTags, str(1))
			reply(`"0x0"`)
		case "eth_sendRawTransaction":
			f.sent = append(f.sent, str(0))
			if f.sendReply != "" {
				fmt.Fprint(w, f.sendReply)
				return
			}
			reply(`"0xsent"`)
		case "eth_getTransactionReceipt":
			reply(valueOr(f.receipts[str(0)], "null"))
		case "eth_getTransactionByHash":
			if f.knownTxs[str(0)] {
				reply(`{"hash":"x"}`)
			} else {
				reply("null")
			}
		default:
			t.Errorf("unexpected rpc method %s", req.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}
}

func valueOr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func evmTestChain(t *testing.T, chain wallet.Chain, f *fakeRPC) *evmSweepChain {
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	return &evmSweepChain{api: newEVMRPCClient(srv.URL, chain, srv.Client()), chain: chain}
}

func TestEVMSweep_NativeLeavesTheFee(t *testing.T) {
	seed := testSeed(t)
	key, _ := seed.DerivePrivateKey(wallet.Ethereum, 5)
	from, _ := wallet.DeriveAddressFromKey(key, wallet.Ethereum)
	dest, _ := wallet.DeriveAddress(seed, wallet.Ethereum, 0)

	f := &fakeRPC{gasPrice: "0x4a817c800", balances: map[string]string{strings.ToLower(from): "1000000000000000000"}}
	out, err := evmTestChain(t, wallet.Ethereum, f).sweep(context.Background(), sweepRequest{Key: key, Address: from, Asset: "ETH", Destination: dest})
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if out.TxHash != "0xsent" || !out.Amount.Equal(decimal.RequireFromString("0.99958")) {
		t.Fatalf("expected 1 ETH less 21000 x 20 gwei sent, got %+v", out)
	}
	if len(f.sent) != 1 || !strings.HasPrefix(f.sent[0], "0x02") {
		t.Fatalf("expected one signed EIP-1559 transaction broadcast, got %v", f.sent)
	}
}

func TestEVMSweep_NotEconomicalAndEmpty(t *testing.T) {
	seed := testSeed(t)
	key, _ := seed.DerivePrivateKey(wallet.Ethereum, 6)
	from, _ := wallet.DeriveAddressFromKey(key, wallet.Ethereum)

	f := &fakeRPC{gasPrice: "0x4a817c800", balances: map[string]string{strings.ToLower(from): "800000000000000"}}
	if _, err := evmTestChain(t, wallet.Ethereum, f).sweep(context.Background(), sweepRequest{Key: key, Address: from, Asset: "ETH", Destination: from}); err == nil || !strings.Contains(err.Error(), "not economical") {
		t.Fatalf("expected not economical, got %v", err)
	}
	f.balances = map[string]string{}
	if _, err := evmTestChain(t, wallet.Ethereum, f).sweep(context.Background(), sweepRequest{Key: key, Address: from, Asset: "ETH", Destination: from}); err != errNothingToSweep {
		t.Fatalf("expected nothing to sweep, got %v", err)
	}
	if len(f.sent) != 0 {
		t.Fatalf("nothing should have been sent")
	}
}

func TestEVMSweep_TokenTopsUpGasThenSweeps(t *testing.T) {
	seed := testSeed(t)
	key, _ := seed.DerivePrivateKey(wallet.BSC, 7)
	from, _ := wallet.DeriveAddressFromKey(key, wallet.BSC)
	gasKey, _ := seed.DeriveGasFundingPrivateKey(wallet.BSC)
	gasAddr, _ := wallet.DeriveAddressFromKey(gasKey, wallet.BSC)
	dest, _ := wallet.DeriveAddress(seed, wallet.BSC, 0)
	req := sweepRequest{Key: key, GasKey: gasKey, Address: from, Asset: "USDT", Destination: dest}

	// BSC's USDT has 18 decimals: 25 USDT.
	f := &fakeRPC{
		gasPrice: "0x3b9aca00", // 1 gwei
		balances: map[string]string{strings.ToLower(gasAddr): "0"},
		tokens:   map[string]string{strings.ToLower(from): "25000000000000000000"},
	}
	chain := evmTestChain(t, wallet.BSC, f)

	if _, err := chain.sweep(context.Background(), req); err == nil || !strings.Contains(err.Error(), "gas-funding wallet balance too low") {
		t.Fatalf("expected the empty gas wallet reported, got %v", err)
	}

	f.balances[strings.ToLower(gasAddr)] = "1000000000000000000"
	out, err := chain.sweep(context.Background(), req)
	if err != nil || out.GasTxHash != "0xsent" || out.TxHash != "" {
		t.Fatalf("expected a gas top-up first, got %+v %v", out, err)
	}

	f.balances[strings.ToLower(from)] = "10000000000000000" // topped up
	out, err = chain.sweep(context.Background(), req)
	if err != nil || out.TxHash != "0xsent" || !out.Amount.Equal(decimal.NewFromInt(25)) {
		t.Fatalf("expected 25 USDT swept, got %+v %v", out, err)
	}
	if len(f.sent) != 2 {
		t.Fatalf("expected the top-up and the token transfer broadcast, got %d", len(f.sent))
	}
}

func TestEVMSweep_RejectedBroadcastIsAnError(t *testing.T) {
	seed := testSeed(t)
	key, _ := seed.DerivePrivateKey(wallet.Ethereum, 8)
	from, _ := wallet.DeriveAddressFromKey(key, wallet.Ethereum)
	f := &fakeRPC{
		gasPrice:  "0x4a817c800",
		balances:  map[string]string{strings.ToLower(from): "1000000000000000000"},
		sendReply: `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"insufficient funds for gas * price + value"}}`,
	}
	if _, err := evmTestChain(t, wallet.Ethereum, f).sweep(context.Background(), sweepRequest{Key: key, Address: from, Asset: "ETH", Destination: from}); err == nil || !strings.Contains(err.Error(), "insufficient funds") {
		t.Fatalf("expected the node's rejection, got %v", err)
	}
}

func TestEVMTxState(t *testing.T) {
	f := &fakeRPC{
		receipts: map[string]string{
			"0xok":  `{"status":"0x1","blockNumber":"0x10"}`,
			"0xbad": `{"status":"0x0","blockNumber":"0x10"}`,
		},
		knownTxs: map[string]bool{"0xmempool": true},
	}
	chain := evmTestChain(t, wallet.Ethereum, f)
	for tx, want := range map[string]sweepTxState{"0xok": txConfirmed, "0xbad": txFailed, "0xmempool": txPending, "0xgone": txNotFound} {
		if got, err := chain.txState(context.Background(), tx); err != nil || got != want {
			t.Fatalf("%s: got %s (%v), want %s", tx, got, err, want)
		}
	}
}

func TestEVMSweep_NonceCountsPending(t *testing.T) {
	seed := testSeed(t)
	key, _ := seed.DerivePrivateKey(wallet.Ethereum, 9)
	from, _ := wallet.DeriveAddressFromKey(key, wallet.Ethereum)
	f := &fakeRPC{gasPrice: "0x4a817c800", balances: map[string]string{strings.ToLower(from): "1000000000000000000"}}
	if _, err := evmTestChain(t, wallet.Ethereum, f).sweep(context.Background(), sweepRequest{Key: key, Address: from, Asset: "ETH", Destination: from}); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(f.nonceTags) != 1 || f.nonceTags[0] != "pending" {
		t.Fatalf("nonce must count mempool transactions (pending), got %v", f.nonceTags)
	}
}

func TestSweeperCheckRPC(t *testing.T) {
	newSweeper := func(f *fakeRPC) *Sweeper {
		srv := httptest.NewServer(f.handler(t))
		t.Cleanup(srv.Close)
		return NewSweeper(nil, SweepConfig{}, map[wallet.Chain]ChainConfig{
			wallet.BSC: {Enabled: true, RPCURL: srv.URL},
		}, nil, srv.Client())
	}
	if err := newSweeper(&fakeRPC{chainID: "0x38"}).CheckRPC(context.Background()); err != nil {
		t.Fatalf("BSC node on chain 56: %v", err)
	}
	err := newSweeper(&fakeRPC{chainID: "0x1"}).CheckRPC(context.Background())
	if err == nil || !strings.Contains(err.Error(), "BSC_RPC_URL") {
		t.Fatalf("expected a wrong-network error naming BSC_RPC_URL, got %v", err)
	}

	// Unreachable: logged, not fatal.
	srv := httptest.NewServer(http.NotFoundHandler())
	dead := srv.URL
	srv.Close()
	s := NewSweeper(nil, SweepConfig{}, map[wallet.Chain]ChainConfig{wallet.Ethereum: {Enabled: true, RPCURL: dead}}, nil, nil)
	if err := s.CheckRPC(context.Background()); err != nil {
		t.Fatalf("unreachable node must not stop startup: %v", err)
	}
}

func TestEVMRPCErrorsNeverCarryTheURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	dead := srv.URL + "/v2/SECRETKEY123"
	srv.Close()
	_, err := newEVMRPCClient(dead, wallet.Ethereum, http.DefaultClient).SuggestedGasPrice(context.Background())
	if err == nil || strings.Contains(err.Error(), "SECRETKEY123") {
		t.Fatalf("expected an error without the key, got %v", err)
	}
}

func TestBTCSweep_UsesFeeRateAndSendsTheRest(t *testing.T) {
	seed := testSeed(t)
	key, _ := seed.DerivePrivateKey(wallet.Bitcoin, 3)
	from, _ := wallet.DeriveAddressFromKey(key, wallet.Bitcoin)
	dest, _ := wallet.DeriveAddress(seed, wallet.Bitcoin, 0)

	var broadcast string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/address/"+from+"/utxo":
			fmt.Fprint(w, `[{"txid":"`+strings.Repeat("ab", 32)+`","vout":0,"value":100000,"status":{"confirmed":true}},
			               {"txid":"`+strings.Repeat("cd", 32)+`","vout":1,"value":5000,"status":{"confirmed":false}}]`)
		case r.URL.Path == "/fee-estimates":
			fmt.Fprint(w, `{"1":30.5,"3":10,"6":5}`)
		case r.URL.Path == "/tx" && r.Method == http.MethodPost:
			b, _ := io.ReadAll(r.Body)
			broadcast = string(b)
			fmt.Fprint(w, "btctxid")
		case strings.HasPrefix(r.URL.Path, "/tx/") && strings.HasSuffix(r.URL.Path, "/status"):
			if strings.Contains(r.URL.Path, "missing") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			json.NewEncoder(w).Encode(map[string]bool{"confirmed": strings.Contains(r.URL.Path, "mined")})
		default:
			t.Errorf("unexpected blockstream call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	chain := &btcSweepChain{api: &blockstreamClient{apiURL: srv.URL, client: srv.Client()}, client: srv.Client()}

	out, err := chain.sweep(context.Background(), sweepRequest{Key: key, Address: from, Asset: "BTC", Destination: dest})
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	// One confirmed input at 10 sat/vB: 122 vB -> 1220 sats fee.
	if out.TxHash != "btctxid" || !out.Amount.Equal(decimal.New(98780, -8)) || broadcast == "" {
		t.Fatalf("expected 100000 - 1220 sats sent, got %+v (broadcast %q)", out, broadcast)
	}

	for tx, want := range map[string]sweepTxState{"mined": txConfirmed, "mempool": txPending, "missing": txNotFound} {
		if got, err := chain.txState(context.Background(), tx); err != nil || got != want {
			t.Fatalf("%s: got %s (%v), want %s", tx, got, err, want)
		}
	}
}

// recordingTronSender records what the Tron sweep would broadcast over gRPC.
type recordingTronSender struct {
	trx   []int64
	trxTo []string
	trc20 []string
}

func (f *recordingTronSender) SweepTRX(_ context.Context, _ *btcec.PrivateKey, to string, amountSun int64) (string, error) {
	f.trx = append(f.trx, amountSun)
	f.trxTo = append(f.trxTo, to)
	return fmt.Sprintf("trx-%d", len(f.trx)), nil
}

func (f *recordingTronSender) SweepTRC20(_ context.Context, _ *btcec.PrivateKey, to, contract string, amount *big.Int, _ int64) (string, error) {
	f.trc20 = append(f.trc20, to+":"+contract+":"+amount.String())
	return "trc20-1", nil
}

func TestTronSweep(t *testing.T) {
	seed := testSeed(t)
	key, _ := seed.DerivePrivateKey(wallet.Tron, 4)
	from, _ := wallet.DeriveAddressFromKey(key, wallet.Tron)
	dest, _ := wallet.DeriveAddress(seed, wallet.Tron, 0)
	gasKey, _ := seed.DeriveGasFundingPrivateKey(wallet.Tron)
	gasAddr, _ := wallet.DeriveAddressFromKey(gasKey, wallet.Tron)

	accounts := map[string]string{
		from:    `{"data":[{"balance":5000000,"trc20":[{"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t":"12500000"}]}]}`,
		dest:    `{"data":[{"balance":1}]}`,
		gasAddr: `{"data":[{"balance":100000000}]}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/accounts/"):
			fmt.Fprint(w, valueOr(accounts[strings.TrimPrefix(r.URL.Path, "/v1/accounts/")], `{"data":[]}`))
		case r.URL.Path == "/wallet/getaccountresource":
			fmt.Fprint(w, `{"freeNetLimit":600,"freeNetUsed":0}`)
		case r.URL.Path == "/wallet/gettransactioninfobyid":
			switch {
			case strings.Contains(string(body), "ok"):
				fmt.Fprint(w, `{"id":"ok","blockNumber":7,"receipt":{"result":"SUCCESS"}}`)
			case strings.Contains(string(body), "plain"):
				fmt.Fprint(w, `{"id":"plain","blockNumber":7,"receipt":{}}`)
			case strings.Contains(string(body), "bad"):
				fmt.Fprint(w, `{"id":"bad","blockNumber":7,"result":"FAILED","receipt":{"result":"OUT_OF_ENERGY"}}`)
			default:
				fmt.Fprint(w, `{}`)
			}
		case r.URL.Path == "/wallet/gettransactionbyid":
			if strings.Contains(string(body), "mempool") {
				fmt.Fprint(w, `{"txID":"mempool"}`)
			} else {
				fmt.Fprint(w, `{}`)
			}
		default:
			t.Errorf("unexpected trongrid call %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	sender := &recordingTronSender{}
	chain := &tronSweepChain{api: &tronGridWatcherClient{apiURL: srv.URL, client: srv.Client()}, sender: sender}

	// TRX with free bandwidth and an existing destination: the whole balance.
	out, err := chain.sweep(context.Background(), sweepRequest{Key: key, GasKey: gasKey, Address: from, Asset: "TRX", Destination: dest})
	if err != nil || !out.Amount.Equal(decimal.NewFromInt(5)) || len(sender.trx) != 1 || sender.trx[0] != 5_000_000 {
		t.Fatalf("expected the whole 5 TRX swept, got %+v %v %v", out, err, sender.trx)
	}

	// USDT with 5 TRX on the address: topped up to 20 TRX first.
	out, err = chain.sweep(context.Background(), sweepRequest{Key: key, GasKey: gasKey, Address: from, Asset: "USDT", Destination: dest})
	if err != nil || out.GasTxHash == "" || sender.trx[1] != 15_000_000 || sender.trxTo[1] != from {
		t.Fatalf("expected a 15 TRX top-up to %s, got %+v %v %v", from, out, err, sender.trx)
	}

	// Enough TRX now: the 12.5 USDT goes out.
	accounts[from] = `{"data":[{"balance":20000000,"trc20":[{"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t":"12500000"}]}]}`
	out, err = chain.sweep(context.Background(), sweepRequest{Key: key, GasKey: gasKey, Address: from, Asset: "USDT", Destination: dest})
	if err != nil || !out.Amount.Equal(decimal.RequireFromString("12.5")) || len(sender.trc20) != 1 {
		t.Fatalf("expected 12.5 USDT swept, got %+v %v", out, err)
	}

	for tx, want := range map[string]sweepTxState{"ok": txConfirmed, "plain": txConfirmed, "bad": txFailed, "mempool": txPending, "gone": txNotFound} {
		if got, err := chain.txState(context.Background(), tx); err != nil || got != want {
			t.Fatalf("%s: got %s (%v), want %s", tx, got, err, want)
		}
	}
}
