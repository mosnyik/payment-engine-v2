// Command watcher is the on-chain deposit watcher, deployed as its own
// container next to cmd/server (docker-compose.yml's deposit-watcher
// service, restarted automatically). It polls only addresses we have issued
// — self-custody and tenant-provided (merchant) wallets — starting the
// moment one is issued (Postgres LISTEN/NOTIFY from the reservation
// trigger) and stopping once the deposit is confirmed or the address has
// gone unpaid for WATCHER_MAX_WATCH_AGE.
//
// Deposit transitions are written to the outbox (treasury.deposit_detected/
// confirmed/replaced); cmd/server's event dispatcher delivers them to the
// session and settlement modules, so this process never runs a dispatcher
// of its own. It reads the same .env as cmd/server.
package main

import (
	"context"
	"log"
	"os/signal"
	"syscall"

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

	watcher := treasury.NewWatcher(treasuryStore, treasury.WatcherConfig(cfg.Treasury.Watcher), map[wallet.Chain]treasury.ChainConfig{
		wallet.Bitcoin:  treasury.ChainConfig(cfg.Treasury.Bitcoin),
		wallet.Ethereum: treasury.ChainConfig(cfg.Treasury.Ethereum),
		wallet.BSC:      treasury.ChainConfig(cfg.Treasury.BSC),
		wallet.Tron:     treasury.ChainConfig(cfg.Treasury.Tron),
	}, nil)
	if alerter := settlement.NewOpsAlerter(pool, settlement.TelegramConfig(cfg.Settlement.Telegram)); alerter != nil {
		watcher.SetOpsAlerter(alerter)
	}

	chains := watcher.Chains()
	if len(chains) == 0 {
		log.Printf("watcher: no chain enabled (BITCOIN_ENABLED / ETHEREUM_ENABLED / BSC_ENABLED / TRON_ENABLED) — nothing will be detected")
	}
	log.Printf("watcher: started; chains %v, poll every %s, stop watching unpaid addresses after %s",
		chains, cfg.Treasury.Watcher.PollInterval, cfg.Treasury.Watcher.MaxWatchAge)

	go treasury.ListenForNewReservations(ctx, pool, watcher)
	watcher.Run(ctx)
	log.Printf("watcher: stopped")
	return nil
}
