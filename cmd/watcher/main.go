// Command watcher is the on-chain deposit watcher, deployed as its own
// container next to cmd/server (docker-compose.yml's deposit-watcher
// service, restarted automatically). It polls only addresses we have issued
// — self-custody and tenant-provided (merchant) wallets — starting the
// moment one is issued (Postgres LISTEN/NOTIFY from the reservation
// trigger) and stopping once the deposit is confirmed or the address has
// gone unpaid for WATCHER_MAX_WATCH_AGE.
//
// With SWEEPER_ENABLED it also runs the sweeper (internal/treasury/sweep.go),
// which moves confirmed deposits out of our HD addresses, follows each sweep
// to confirmation, retries failures, and pages ops on Telegram when a sweep
// needs a person.
//
// Deposit transitions are written to the outbox (treasury.deposit_detected/
// confirmed/replaced); cmd/server's event dispatcher delivers them to the
// session and settlement modules, so this process never runs a dispatcher
// of its own. It reads the same .env as cmd/server.
package main

import (
	"context"
	"errors"
	"log"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/shopspring/decimal"

	"github.com/google/uuid"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/platform/config"
	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/platform/eventbus"
	"github.com/sirfi/payment-engine-v2/internal/settlement"
	"github.com/sirfi/payment-engine-v2/internal/tenant"
	"github.com/sirfi/payment-engine-v2/internal/treasury"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

// tenantWebhooks adapts tenant.Store to treasury.TenantWebhookLookup, for
// the deposit notifications tenant-provided wallets get.
type tenantWebhooks struct{ store *tenant.Store }

func (t tenantWebhooks) GetWebhookConfig(ctx context.Context, tenantID uuid.UUID) (string, string, bool, error) {
	return t.store.WebhookConfig(ctx, tenantID)
}

func run() error {
	cfg, err := config.LoadEnv()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	// Same migrations as cmd/server (golang-migrate locks, so whichever
	// container starts first applies them) — the reservation trigger this
	// listens on comes from one.
	if err := db.Migrate(cfg.DatabaseURL, "migrations"); err != nil {
		return err
	}

	tenantStore, err := tenant.New(pool, cfg.TenantSecretEncryptionKey)
	if err != nil {
		return err
	}
	treasuryStore := treasury.New(pool, corridor.New(pool), treasury.Config{
		Busha:                   treasury.CollectionProviderConfig(cfg.Treasury.Busha),
		Bitcoin:                 treasury.ChainConfig(cfg.Treasury.Bitcoin),
		Ethereum:                treasury.ChainConfig(cfg.Treasury.Ethereum),
		BSC:                     treasury.ChainConfig(cfg.Treasury.BSC),
		Tron:                    treasury.ChainConfig(cfg.Treasury.Tron),
		Watcher:                 treasury.WatcherConfig(cfg.Treasury.Watcher),
		TenantWebhookTimeout:    cfg.Treasury.TenantWebhookTimeout,
		TenantWebhookMaxRetries: cfg.Treasury.TenantWebhookMaxRetries,
		SandboxMode:             cfg.SandboxMode,
	})
	// The HD seed, for sweeps to sign with; same .env
	// values and fail-at-startup rule as cmd/server.
	if cfg.Treasury.HDSeedPhraseEncrypted != "" {
		if err := treasuryStore.LoadHDWalletSeed(cfg.Treasury.HDSeedPhraseEncrypted, cfg.Treasury.HDWalletSeedEncryptionKey); err != nil {
			return err
		}
	}
	defer treasuryStore.Close()

	// Publishing only: deposit events land in the outbox for cmd/server.
	treasuryStore.SetEventBus(eventbus.New(pool, cfg.EventbusBatchSize))
	treasuryStore.SetTenantWebhookLookup(tenantWebhooks{store: tenantStore})

	chainConfigs := map[wallet.Chain]treasury.ChainConfig{
		wallet.Bitcoin:  treasury.ChainConfig(cfg.Treasury.Bitcoin),
		wallet.Ethereum: treasury.ChainConfig(cfg.Treasury.Ethereum),
		wallet.BSC:      treasury.ChainConfig(cfg.Treasury.BSC),
		wallet.Tron:     treasury.ChainConfig(cfg.Treasury.Tron),
	}
	watcher := treasury.NewWatcher(treasuryStore, treasury.WatcherConfig(cfg.Treasury.Watcher), chainConfigs, nil)
	if alerter := settlement.NewOpsAlerter(pool, settlement.TelegramConfig(cfg.Settlement.Telegram)); alerter != nil {
		watcher.SetOpsAlerter(alerter)
	}

	var sweeperDone sync.WaitGroup
	if cfg.Treasury.Sweep.Enabled {
		sweeper, closeSweeper, err := buildSweeper(ctx, cfg, treasuryStore, chainConfigs)
		if err != nil {
			return err
		}
		defer closeSweeper()
		watcher.SetSweeper(sweeper)
		sweeperDone.Add(1)
		go func() {
			defer sweeperDone.Done()
			sweeper.Run(ctx, cfg.Treasury.Sweep.PollInterval)
		}()
		log.Printf("watcher: sweeper started; chains %v, every %s, up to %d attempts %s apart",
			sweeper.Chains(), cfg.Treasury.Sweep.PollInterval, cfg.Treasury.Sweep.MaxAttempts, cfg.Treasury.Sweep.RetryDelay)
	} else {
		log.Printf("watcher: sweeper off (SWEEPER_ENABLED=false) — deposits at our HD addresses stay where they land")
	}

	chains := watcher.Chains()
	if len(chains) == 0 {
		log.Printf("watcher: no chain enabled (BITCOIN_ENABLED / ETHEREUM_ENABLED / BSC_ENABLED / TRON_ENABLED) — nothing will be detected")
	}
	log.Printf("watcher: started; chains %v, poll every %s, stop watching unpaid addresses after %s",
		chains, cfg.Treasury.Watcher.PollInterval, cfg.Treasury.Watcher.MaxWatchAge)

	go treasury.ListenForNewReservations(ctx, pool, watcher)
	watcher.Run(ctx)
	sweeperDone.Wait() // before the deferred Close zeroes the seed
	log.Printf("watcher: stopped")
	return nil
}

// buildSweeper builds the sweeper and, when TRON_GRPC_ENDPOINT is set, the
// Tron signing client it broadcasts with. The returned func closes it.
func buildSweeper(ctx context.Context, cfg *config.Config, store *treasury.Store, chains map[wallet.Chain]treasury.ChainConfig) (*treasury.Sweeper, func(), error) {
	if !store.HDWalletEnabled() {
		return nil, nil, errors.New("watcher: SWEEPER_ENABLED needs the HD wallet seed (HD_SEED_PHRASE_ENCRYPTED and HD_SEED_ENCRYPTION_KEY)")
	}
	threshold, err := decimal.NewFromString(cfg.Treasury.Sweep.StableBalanceThreshold)
	if err != nil {
		return nil, nil, errors.New("watcher: invalid SWEEP_STABLE_BALANCE_THRESHOLD")
	}

	closer := func() {}
	var tron *wallet.TronClient
	switch {
	case cfg.Treasury.Sweep.TronGRPCEndpoint != "":
		tron = wallet.NewTronClient(cfg.Treasury.Sweep.TronGRPCEndpoint)
		if err := tron.Connect(cfg.Treasury.Tron.APIKey, cfg.Treasury.Sweep.TronGRPCTLS); err != nil {
			return nil, nil, err
		}
		closer = tron.Close
	case cfg.Treasury.Tron.Enabled:
		log.Printf("watcher: TRON_ENABLED but TRON_GRPC_ENDPOINT is not set — Tron sweeps will fail (and page ops) until it is")
	}

	sweeper := treasury.NewSweeper(store, treasury.SweepConfig{
		StableBalanceThreshold: threshold,
		StableTimeBackstop:     cfg.Treasury.Sweep.StableTimeBackstop,
		MaxAttempts:            cfg.Treasury.Sweep.MaxAttempts,
		RetryDelay:             cfg.Treasury.Sweep.RetryDelay,
	}, chains, tron, nil)
	if alerter := settlement.NewSweepAlerter(settlement.TelegramConfig(cfg.Settlement.Telegram)); alerter != nil {
		sweeper.SetAlerter(alerter)
	}
	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := sweeper.CheckRPC(checkCtx); err != nil {
		closer()
		return nil, nil, err
	}
	return sweeper, closer, nil
}
