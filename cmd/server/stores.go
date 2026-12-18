package main

import (
	"context"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/compliance"
	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/bank"
	"github.com/sirfi/payment-engine-v2/internal/kyc"
	"github.com/sirfi/payment-engine-v2/internal/ledger"
	"github.com/sirfi/payment-engine-v2/internal/notification"
	"github.com/sirfi/payment-engine-v2/internal/platform/adminauth"
	"github.com/sirfi/payment-engine-v2/internal/platform/audit"
	"github.com/sirfi/payment-engine-v2/internal/platform/config"
	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/platform/eventbus"
	"github.com/sirfi/payment-engine-v2/internal/platform/ratelimit"
	"github.com/sirfi/payment-engine-v2/internal/rate"
	"github.com/sirfi/payment-engine-v2/internal/session"
	"github.com/sirfi/payment-engine-v2/internal/settlement"
	"github.com/sirfi/payment-engine-v2/internal/tenant"
	"github.com/sirfi/payment-engine-v2/internal/treasury"
)

// appStores is every module Store the running server needs, built exactly
// once and shared between the HTTP router and the background jobs
// (eventbus dispatcher, rate fetch job, session TTL sweep). Sharing matters
// specifically for treasuryStore/sessionStore/bus: an event published by
// one instance is invisible to a dispatcher running on another, so the
// HTTP-facing session-creation path and the started dispatcher must be the
// same objects, not independent copies.
type appStores struct {
	tenant       *tenant.Store
	compliance   *compliance.Store
	admin        *adminauth.Store
	corridor     *corridor.Store
	rate         *rate.Store
	treasury     *treasury.Store
	session      *session.Store
	ledger       *ledger.Ledger
	settlement   *settlement.Store
	notification *notification.Store
	bus          *eventbus.Bus
	audit        *audit.Logger
	ratelimit    *ratelimit.Limiter
	kyc          *kyc.Service
	bank         *bank.Service

	// adminOIDC is nil unless ADMIN_OIDC_ISSUER_URL is configured — see
	// buildRouter, which only registers the two admin OIDC routes when
	// this is non-nil. Password login (POST /admin/login) is unaffected
	// either way.
	adminOIDC *adminauth.OIDCAuthenticator
}

func buildStores(ctx context.Context, cfg *config.Config, pool *db.Pool) (*appStores, error) {
	tenantStore, err := tenant.New(pool, cfg.TenantSecretEncryptionKey)
	if err != nil {
		return nil, fmt.Errorf("build stores: %w", err)
	}
	// Reuses the same configured email vendor adapter Phase 7's ops-alert
	// pipeline uses (see internal/notification.NewEmailProvider) for
	// portal magic-link delivery — one email integration, not two. Disabled
	// by default like every other provider in this codebase until
	// NOTIFICATION_EMAIL_* is actually configured.
	tenantStore.SetEmailSender(notification.NewEmailProvider(notification.EmailProviderConfig(cfg.Notification.Email)))
	tenantStore.SetAllowedPortalOrigins(cfg.PortalAllowedOrigins)

	complianceRegistry := compliance.NewRegistry()
	if cfg.SandboxMode {
		complianceRegistry.Register(compliance.SandboxProvider{})
	}
	if cfg.Youverify.Enabled {
		complianceRegistry.Register(compliance.NewYouverifyProvider(cfg.Youverify.APIURL, cfg.Youverify.APIKey))
	}
	complianceStore := compliance.New(pool, complianceRegistry)
	adminStore := adminauth.New(pool, cfg.AdminSessionTTL)
	corridorStore := corridor.New(pool)

	// Config-driven sandbox corridor/provider-binding seeding — must happen
	// before the rate engine's CurrentRateJob starts in main.go (its own
	// warm-up run needs ListActiveFiatCurrencies to already see these), and
	// before any request can reach session.CreateSession.
	if cfg.SandboxMode {
		if err := seedSandboxCorridors(ctx, corridorStore, complianceStore, cfg.SandboxCorridors, cfg.SandboxCollectionProvider); err != nil {
			return nil, fmt.Errorf("build stores: %w", err)
		}
	}

	// Phase 10: gates GrantCorridorEntitlement's compliance check — a
	// tenant can only activate an entitlement on a corridor whose fiat
	// currency an approved KYB case actually declared. Both corridorStore
	// and complianceStore already exist at this point, so this can wire
	// immediately rather than waiting on anything built further down.
	tenantStore.SetJurisdictionGate(corridorStore, complianceStore)

	rateStore := rate.New(pool, rate.Config{
		CoinMarketCapAPIKey: cfg.RateEngine.CoinMarketCapAPIKey,
		Busha:               rate.ProviderConfig(cfg.RateEngine.Busha),
		LiquidRamp:          rate.ProviderConfig(cfg.RateEngine.LiquidRamp),
		Anchor:              rate.ProviderConfig(cfg.RateEngine.Anchor),
	})

	// A hand-built config.Config (e.g. a test fixture that doesn't go
	// through config.Load, which always defaults this to "1000") may leave
	// this as the zero-value empty string — treated as 0, not a startup
	// failure, since no test exercises real sweep-threshold behavior
	// through this path.
	stableThresholdStr := cfg.Treasury.Sweep.StableBalanceThreshold
	if stableThresholdStr == "" {
		stableThresholdStr = "0"
	}
	stableThreshold, err := decimal.NewFromString(stableThresholdStr)
	if err != nil {
		return nil, fmt.Errorf("build stores: invalid SWEEP_STABLE_BALANCE_THRESHOLD: %w", err)
	}
	treasuryStore := treasury.New(pool, corridorStore, treasury.Config{
		Busha:    treasury.CollectionProviderConfig(cfg.Treasury.Busha),
		Bitcoin:  treasury.ChainConfig(cfg.Treasury.Bitcoin),
		Ethereum: treasury.ChainConfig(cfg.Treasury.Ethereum),
		BSC:      treasury.ChainConfig(cfg.Treasury.BSC),
		Tron:     treasury.ChainConfig(cfg.Treasury.Tron),
		Watcher:  treasury.WatcherConfig(cfg.Treasury.Watcher),
		Sweep: treasury.SweepConfig{
			StableBalanceThreshold: stableThreshold,
			StableTimeBackstop:     cfg.Treasury.Sweep.StableTimeBackstop,
		},
		TenantWebhookTimeout:    cfg.Treasury.TenantWebhookTimeout,
		TenantWebhookMaxRetries: cfg.Treasury.TenantWebhookMaxRetries,
		SandboxMode:             cfg.SandboxMode,
	})

	// The eventbus dispatcher itself is started from main.go (needs a
	// long-lived ctx); every subscriber must register before that happens
	// (see eventbus.Subscribe's doc comment), so wiring publishers/
	// subscribers happens here, at construction time.
	// The platform HD seed (HD_SEED_PHRASE_ENCRYPTED, v1's format). Unset
	// leaves HD addresses off; set but undecryptable fails startup rather
	// than silently issuing no addresses.
	if cfg.Treasury.HDSeedPhraseEncrypted != "" {
		if err := treasuryStore.LoadHDWalletSeed(cfg.Treasury.HDSeedPhraseEncrypted, cfg.Treasury.HDWalletSeedEncryptionKey); err != nil {
			return nil, fmt.Errorf("build stores: %w", err)
		}
	}

	bus := eventbus.New(pool, cfg.EventbusBatchSize)
	treasuryStore.SetEventBus(bus)
	complianceStore.SetEventBus(bus)

	sessionStore := session.New(pool, corridorStore, complianceStore, rateStore, treasuryStore, tenantStore, bus)
	sessionStore.RegisterEventHandlers()

	ledgerStore := ledger.New(pool)
	ledgerStore.SetEventBus(bus)
	settlementStore := settlement.New(pool, ledgerStore, corridorStore, sessionStore, treasuryStore, rateStore, settlement.Config{
		CNGN:        settlement.SettlementProviderConfig(cfg.Settlement.CNGN),
		Flutterwave: settlement.SettlementProviderConfig(cfg.Settlement.Flutterwave),
		Paystack:    settlement.SettlementProviderConfig(cfg.Settlement.Paystack),
		Monnify:     settlement.SettlementProviderConfig(cfg.Settlement.Monnify),
		HydrogenPay: settlement.SettlementProviderConfig(cfg.Settlement.HydrogenPay),
		Hyparrow:    settlement.HyparrowConfig(cfg.Settlement.Hyparrow),
		Telegram:    settlement.TelegramConfig(cfg.Settlement.Telegram),
		WhatsApp:    settlement.WhatsAppConfig(cfg.Settlement.WhatsApp),
		SandboxMode: cfg.SandboxMode,
	})
	settlementStore.SetEventBus(bus)
	settlementStore.RegisterEventHandlers()
	// Payout bank details are checked when a session is created, before
	// any crypto is collected (settlement/destination.go).
	sessionStore.SetDestinationVerifier(settlementStore)

	notificationStore := notification.New(pool, tenantStore, notification.Config{
		OpsAlertEmail: cfg.Notification.OpsAlertEmail,
		Email:         notification.EmailProviderConfig(cfg.Notification.Email),
	})
	notificationStore.SetEventBus(bus)
	notificationStore.RegisterEventHandlers()

	// Phase 13: admin SSO/OIDC login, feature-gated on ADMIN_OIDC_ISSUER_URL
	// being set. Discovery is a network call against the IdP — doing it
	// here means a misconfigured/unreachable IdP fails app startup loudly,
	// the same "fail closed at boot" discipline SetJurisdictionGate above
	// follows, rather than surfacing as a mysterious 500 on the first
	// admin's first login attempt.
	var adminOIDC *adminauth.OIDCAuthenticator
	if cfg.AdminOIDC.IssuerURL != "" {
		adminOIDC, err = adminauth.NewOIDCAuthenticator(ctx, adminauth.OIDCConfig(cfg.AdminOIDC))
		if err != nil {
			return nil, fmt.Errorf("build stores: %w", err)
		}
	}

	// KYC as a service: sandbox mode always answers with simulated results
	// (never billed); otherwise Nuban when configured, else none and
	// POST /v2/kyc/verify answers 503. The ID-number hash key is derived
	// from the tenant-secret encryption key (kyc.New domain-separates it).
	var kycProvider kyc.Provider
	switch {
	case cfg.SandboxMode:
		kycProvider = kyc.SandboxProvider{}
	case cfg.NubanKYC.Enabled:
		kycProvider = kyc.NewNubanProvider(cfg.NubanKYC.APIURL, cfg.NubanKYC.APIKey)
	}
	kycService := kyc.New(pool, kycProvider, cfg.TenantSecretEncryptionKey)

	// Bank account lookup: same pattern — simulated in sandbox, Nuban when
	// NUBAN_API_KEY is set, else POST /v2/banks/resolve answers 503.
	var bankResolver bank.Resolver
	switch {
	case cfg.SandboxMode:
		bankResolver = bank.SandboxResolver{}
	case cfg.NubanBank.Enabled():
		bankResolver = bank.NewNubanResolver(cfg.NubanBank.APIURL, cfg.NubanBank.APIKey)
	}

	return &appStores{
		kyc:          kycService,
		bank:         bank.New(bankResolver),
		tenant:       tenantStore,
		compliance:   complianceStore,
		admin:        adminStore,
		corridor:     corridorStore,
		rate:         rateStore,
		treasury:     treasuryStore,
		session:      sessionStore,
		ledger:       ledgerStore,
		settlement:   settlementStore,
		notification: notificationStore,
		bus:          bus,
		audit:        audit.New(pool),
		// One-minute window to match ISP §6's "req/min" framing — shared by
		// both gateway.HMACMiddleware's per-tenant-tier limiting and
		// buildRouter's IP-based limiting on the public auth routes (see
		// ratelimit.IPMiddleware's own doc comment on why its group prefix
		// keeps those two uses from sharing a budget).
		ratelimit: ratelimit.New(time.Minute),
		adminOIDC: adminOIDC,
	}, nil
}
