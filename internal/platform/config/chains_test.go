package config_test

import (
	"strings"
	"testing"

	"github.com/sirfi/payment-engine-v2/internal/platform/config"
)

// Chain credentials are read under v1's variable names, so one .env block
// serves both deployments.
func TestLoad_ChainsUseV1Names(t *testing.T) {
	src := mapSource{
		"DATABASE_URL": "postgres://test:test@localhost/test", "TENANT_SECRET_ENCRYPTION_KEY": validTestKey,
		"ETHEREUM_ENABLED": "true", "BSC_ENABLED": "true",
		"ETHERSCAN_API_KEY": "es-key", "ETHERSCAN_API_URL": "https://api.etherscan.io/v2/api",
		"ETHEREUM_RPC_URL":    "https://eth-mainnet.g.alchemy.com/v2/KEY",
		"BLOCKSTREAM_API_URL": "https://blockstream.info/api",
		"TRONGRID_API_URL":    "https://api.trongrid.io", "TRONGRID_API_KEY": "tg-key",
		// v2's old names are no longer read.
		"ETHEREUM_API_KEY": "old", "TRON_API_KEY": "old",
	}
	cfg, err := config.Load(src)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	tr := cfg.Treasury
	if tr.Ethereum.APIKey != "es-key" || tr.Ethereum.APIURL != "https://api.etherscan.io/v2/api" || tr.Ethereum.RPCURL != "https://eth-mainnet.g.alchemy.com/v2/KEY" {
		t.Fatalf("ethereum: %+v", tr.Ethereum)
	}
	// BSC falls back to the Etherscan key (Etherscan V2 covers BSC) and to
	// v1's default public RPC.
	if tr.BSC.APIKey != "es-key" || tr.BSC.RPCURL != "https://bsc-dataseed.binance.org" {
		t.Fatalf("bsc: %+v", tr.BSC)
	}
	if tr.Bitcoin.APIURL != "https://blockstream.info/api" || tr.Tron.APIKey != "tg-key" || tr.Tron.APIURL != "https://api.trongrid.io" {
		t.Fatalf("bitcoin/tron: %+v %+v", tr.Bitcoin, tr.Tron)
	}

	src["BSCSCAN_API_KEY"] = "bsc-key"
	if cfg, _ := config.Load(src); cfg.Treasury.BSC.APIKey != "bsc-key" {
		t.Fatalf("BSCSCAN_API_KEY should win over ETHERSCAN_API_KEY, got %q", cfg.Treasury.BSC.APIKey)
	}

	delete(src, "ETHEREUM_RPC_URL")
	if cfg, _ := config.Load(src); cfg.Treasury.Ethereum.RPCURL != "https://eth.llamarpc.com" {
		t.Fatalf("expected v1's default ethereum rpc, got %q", cfg.Treasury.Ethereum.RPCURL)
	}

	src["ETHEREUM_RPC_URL"] = "eth-mainnet.g.alchemy.com/v2/SECRET"
	_, err = config.Load(src)
	if err == nil || !strings.Contains(err.Error(), "ETHEREUM_RPC_URL") || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("expected ETHEREUM_RPC_URL rejected without echoing it, got %v", err)
	}
}
