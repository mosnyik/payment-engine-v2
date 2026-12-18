// Package config is the single place secrets and tunable settings are
// loaded and validated at startup. Every other package receives values from
// a *Config passed in by main.go — nothing reaches for os.Getenv itself.
// Swapping the source (env vars today, a real secrets manager later) means
// implementing Source once; no call site anywhere else changes.
package config

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// localDevDatabaseURL matches .env.example — if this is still the value in
// production, someone deployed without setting a real DATABASE_URL.
const localDevDatabaseURL = "postgres://payment_engine:local_dev_only@localhost:5433/2settle?sslmode=disable"

// localDevTenantSecretEncryptionKey matches .env.example — same
// dev-default-in-production rejection as localDevDatabaseURL.
const localDevTenantSecretEncryptionKey = "REPLACE_WITH_YOUR_OWN_32_BYTE_HEX_KEY"

type Config struct {
	// Environment is "development" (default) or "production", read from
	// APP_ENV. Gates the weak/placeholder-secret checks below.
	Environment string

	// SandboxMode switches on the fake compliance/treasury/settlement
	// providers (see each package's sandbox_provider.go) instead of the
	// real ones — a second, independent deployment of this same binary
	// against its own database, not a per-request flag (docs/SANDBOX_PLAN.md).
	SandboxMode bool

	// SandboxCorridors is a comma-separated list of "cryptoAsset:cryptoNetwork:fiatCurrency"
	// triples (e.g. "USDT:SANDBOX:NGN") — cmd/server upserts one corridor per
	// entry at startup, with compliance/collection/settlement provider
	// bindings pointed at the sandbox fakes, only when SandboxMode is set.
	// Only meaningful in sandbox mode; ignored otherwise.
	SandboxCorridors          string
	SandboxCollectionProvider string

	DatabaseURL string

	// TenantSecretEncryptionKey encrypts tenant credentials (e.g. HMAC
	// secrets) at rest — see internal/platform/crypto. Interim measure, not
	// a KMS: still a key colocated with app config, same limitation flagged
	// for the HD wallet seed key in ARCHITECTURE.md §2, just applied here
	// too rather than leaving tenant secrets in plaintext.
	TenantSecretEncryptionKey []byte

	// Operational tuning — previously hardcoded constants in their owning
	// packages, now settable per-environment without a rebuild.
	HMACClockSkew        time.Duration // default 5m
	AdminSessionTTL      time.Duration // default 12h
	EventbusBatchSize    int           // default 50
	EventbusPollInterval time.Duration // default 2s

	// OutboxRetention/OutboxCleanupInterval are Phase 9's outbox-table
	// cleanup job (internal/platform/eventbus.CleanupJob) — retention
	// defaults to 12 months, the same window chosen for request_audit_log
	// below, since neither is a compliance-mandated minimum the way
	// financial/session records are (ISP §7's 5-year figure) — this is
	// operational hygiene on a hot-write table, not a retention obligation.
	OutboxRetention       time.Duration // default 8760h (12 months)
	OutboxCleanupInterval time.Duration // default 24h

	// AuditLogRetention/AuditLogRetentionCheckInterval are Phase 9's
	// request_audit_log purge job (internal/platform/audit.RetentionJob) —
	// ISP §7: "technical audit logs ... retained for 12 months on a rolling
	// basis". Deliberately separate from OutboxRetention above even though
	// the default value is the same today — these are two different
	// policies that happen to agree, not one shared number.
	AuditLogRetention              time.Duration // default 8760h (12 months)
	AuditLogRetentionCheckInterval time.Duration // default 24h

	HTTPAddr string // default :3700

	// PortalAllowedOrigins (PORTAL_ALLOWED_ORIGINS, comma-separated) is the
	// allowlist of tenant-portal frontend origins ("scheme://host[:port]")
	// a client may pass as portal_url to /v2/portal/login and
	// /v2/portal/register — internal/tenant.ValidatePortalURL. The magic
	// link is built as "{portal_url}/verify?token=...", so any path under
	// an allowed origin works without a config change. Empty by default,
	// which rejects every portal_url (fail closed).
	PortalAllowedOrigins []string

	// Youverify is the KYB screening vendor (internal/compliance
	// YouverifyProvider). Disabled by default: KYB cases then go straight
	// to the manual hold queue. Ignored in SANDBOX_MODE, which always
	// auto-approves.
	Youverify YouverifyConfig

	// NubanKYC is the identity-lookup vendor behind POST /v2/kyc/verify
	// (internal/kyc NubanProvider). Disabled by default: the endpoint then
	// answers 503, unless SANDBOX_MODE is on (free simulated results).
	NubanKYC NubanKYCConfig

	// NubanBank is the account-name lookup behind POST /v2/banks/resolve
	// (internal/bank NubanResolver) — v1's NUBAN_API_KEY. Off when the key
	// is unset: the endpoint then answers 503, unless SANDBOX_MODE is on.
	NubanBank NubanBankConfig

	RateEngine   RateEngineConfig
	Treasury     TreasuryConfig
	Session      SessionConfig
	Settlement   SettlementConfig
	Notification NotificationConfig
	Ledger       LedgerConfig
	AdminOIDC    AdminOIDCConfig
}

// AdminOIDCConfig is Phase 13's admin SSO login — generic OIDC, any
// compliant IdP works via these four values, no vendor-specific code. All
// optional: an empty IssuerURL means the feature is off (the two admin
// OIDC routes aren't registered at all), which is the default for every
// environment that hasn't set up an IdP — password login via
// POST /admin/login is unaffected either way.
type AdminOIDCConfig struct {
	IssuerURL    string
	ClientID     string
	ClientSecret string

	// RedirectURL must exactly match the callback URL registered at the
	// IdP, e.g. https://api.example.com/v2/admin/login/oidc/callback.
	RedirectURL string
}

// LedgerConfig is Phase 8's reconciliation job's operational tuning — see
// internal/ledger/reconcile.go. A background integrity check, not
// latency-sensitive, so the default poll interval is far coarser than
// settlement/notification's near-real-time jobs.
type LedgerConfig struct {
	ReconcileInterval time.Duration // default 5m
}

// SessionConfig is Phase 5's session module's operational tuning. The
// 30-minute TTL/SLA line itself is a fixed design decision (ARCHITECTURE.md
// §8), not an ops knob — only how often the background sweep checks for it
// is configurable here, same split rate.DefaultLockTTL draws.
type SessionConfig struct {
	TTLCheckInterval time.Duration // default 30s
}

// RateProviderConfig configures one external HTTP rate-provider adapter
// (Busha, LiquidRamp, Anchor) — see internal/rate. All default disabled:
// none of these have a real endpoint/response shape wired in yet.
// YouverifyConfig is the KYB vendor's settings (YOUVERIFY_*).
type YouverifyConfig struct {
	Enabled bool
	APIURL  string // default https://api.youverify.co (live, billed)
	APIKey  string
}

// NubanKYCConfig is the KYC vendor's settings (NUBAN_KYC_*). Separate
// from the account-lookup NUBAN_API_KEY (NubanBankConfig): different
// product and host.
type NubanKYCConfig struct {
	Enabled bool
	APIURL  string // default https://api-kycdata.nuban.com.ng (live, billed)
	APIKey  string
}

// NubanBankConfig is Nuban's account-name lookup (NUBAN_API_KEY,
// NUBAN_API_URL) — same key and API as v1, a different product from
// NubanKYCConfig.
type NubanBankConfig struct {
	APIURL string // default https://app.nuban.com.ng
	APIKey string
}

// Enabled reports whether a key is configured.
func (c NubanBankConfig) Enabled() bool { return c.APIKey != "" }

type RateProviderConfig struct {
	Enabled bool
	APIURL  string
	APIKey  string
}

// RateEngineConfig is the rate engine's operational tuning — see
// ARCHITECTURE.md §7.
type RateEngineConfig struct {
	CoinMarketCapAPIKey string
	FetchInterval       time.Duration // default 30s
	Busha               RateProviderConfig
	LiquidRamp          RateProviderConfig
	Anchor              RateProviderConfig

	// CurrentRateInterval tunes rate.CurrentRateJob — how often the
	// persisted "best rate" (current_rates, read by both LockRate and the
	// public GET /v2/rate/{fiatCurrency} endpoint) is recomputed. A
	// separate knob from FetchInterval: that one keeps provider_rates warm
	// for external HTTP-fetched providers, this one is the downstream
	// selection step.
	CurrentRateInterval time.Duration // default 15m
}

// CollectionProviderConfig configures one external crypto-collection
// adapter (see internal/treasury) — a different credential surface from
// RateProviderConfig even for the same partner (Busha), since rate-quote
// and collection are separate APIs. Default disabled: no real endpoint or
// webhook signature scheme is wired in yet.
type CollectionProviderConfig struct {
	Enabled       bool
	APIURL        string
	APIKey        string
	WebhookSecret string
}

// TreasuryConfig is treasury's operational tuning — see internal/treasury
// and ARCHITECTURE.md §2/§3.
type TreasuryConfig struct {
	Busha CollectionProviderConfig

	// HDWalletSeedEncryptionKey (HD_SEED_ENCRYPTION_KEY, 32 bytes hex)
	// decrypts HDSeedPhraseEncrypted and the tenant-supplied parent
	// mnemonics stored in treasury_hd_parents.
	HDWalletSeedEncryptionKey []byte
	// HDSeedPhraseEncrypted (HD_SEED_PHRASE_ENCRYPTED) is the platform's
	// BIP39 mnemonic, AES-256-GCM encrypted in v1's iv:authTag:ciphertext
	// format — the same .env values as v1. Empty leaves HD wallets off.
	HDSeedPhraseEncrypted string

	Bitcoin  ChainConfig
	Ethereum ChainConfig
	BSC      ChainConfig
	Tron     ChainConfig

	Watcher WatcherConfig
	Sweep   SweepConfig

	// TenantWebhookTimeout/TenantWebhookMaxRetries tune the minimal
	// tenant-custom-wallet notification sender — see internal/treasury's
	// tenant_notify.go. Intentionally smaller in scope than Phase 7
	// (notification) will eventually be: bounded retries, no persistent
	// delivery log.
	TenantWebhookTimeout    time.Duration // default 10s
	TenantWebhookMaxRetries int           // default 3
}

// SettlementProviderConfig configures one external fiat-payout adapter (see
// internal/settlement) — structurally identical to CollectionProviderConfig
// today, but kept as its own type since it's a different credential surface
// (a settlement partner's payout API, not treasury's collection API), same
// reasoning CollectionProviderConfig's doc comment gives for not reusing
// RateProviderConfig. Default disabled: no real endpoint or webhook
// signature scheme is wired in yet for any of these.
type SettlementProviderConfig struct {
	Enabled       bool
	APIURL        string
	APIKey        string
	WebhookSecret string
}

// HyparrowConfig configures the Hyparrow NGN payout adapter
// (internal/settlement/hyparrow.go). Env names match v1's so the same
// credentials carry over. Disabled unless HYPARROW_ENABLED is set and every
// credential and sender field is present.
type HyparrowConfig struct {
	Enabled          bool
	BaseURL          string
	APIKey           string
	APISecret        string
	WebhookSecret    string
	SenderPhone      string
	SenderEmail      string
	SenderLastname   string
	SenderOthernames string
	Timeout          time.Duration
}

// TelegramConfig configures the ops Telegram group settlement falls back to
// for manual payout (internal/settlement/manual.go). Env names match v1's.
// ChatID (TELEGRAM_CHAT_ID) is one or more ops chat IDs, comma-separated;
// every alert goes to each.
type TelegramConfig struct {
	Enabled       bool
	BotToken      string
	ChatID        string
	WebhookSecret string
	APIURL        string
}

// WhatsAppConfig is Meta's WhatsApp Cloud API for merchant-collection
// settlement: the instruction template out and merchants' replies in
// (internal/settlement/whatsapp.go). Env names match v1's.
type WhatsAppConfig struct {
	SettlementEnabled   bool
	PhoneNumberID       string
	AccessToken         string
	GraphVersion        string
	BaseURL             string
	TemplateName        string
	TemplateLang        string
	AppSecret           string
	WebhookVerifyToken  string
	ProfitAccountBank   string
	ProfitAccountNumber string
	ProfitAccountName   string
}

// SettlementConfig is settlement's operational tuning — see
// internal/settlement and ARCHITECTURE.md §8. Hyparrow is the live NGN
// payout partner, with the Telegram group as the manual fallback;
// CNGN/Flutterwave/Paystack/Monnify/HydrogenPay remain disabled-by-default
// TODO-stub adapters. The retry policy's numbers (3-attempt cap, 10-minute
// confirmation timeout, ~60s backoff) are fixed design constants in
// internal/settlement, not configured here — only how often the two
// background jobs poll is an ops knob.
type SettlementConfig struct {
	CNGN        SettlementProviderConfig
	Flutterwave SettlementProviderConfig
	Paystack    SettlementProviderConfig
	Monnify     SettlementProviderConfig
	HydrogenPay SettlementProviderConfig
	Hyparrow    HyparrowConfig
	Telegram    TelegramConfig
	WhatsApp    WhatsAppConfig

	DispatchPollInterval     time.Duration // default 3s — settlement must be near-real-time
	TimeoutCheckPollInterval time.Duration // default 60s
}

// EmailProviderConfig configures the internal ops-alert email adapter (see
// internal/notification) — disabled by default. Provider selects the
// vendor adapter ("resend" today); unlike the collection/settlement
// partners there's no WebhookSecret field, since this is outbound-only,
// nothing calls back into this system.
type EmailProviderConfig struct {
	Enabled     bool
	Provider    string
	APIURL      string
	APIKey      string
	FromAddress string
	// FromName is the display name shown alongside FromAddress (e.g. "2Settle"
	// renders as "2Settle <noreply@api.2settle.io>") — optional; an empty
	// value falls back to the bare address, same as before this field existed.
	FromName string
}

// NotificationConfig is Phase 7's operational tuning — see internal/notification
// and ARCHITECTURE.md's module map. The retry backoff schedule (30s, 2m,
// 10m, 1h, 6h before dead_letter) is a fixed design constant in
// internal/notification, not configured here, same split
// SettlementConfig's doc comment draws for its own retry policy. OpsAlertEmail
// is a single fixed destination for the email channel (settlement.failed/
// reversed, compliance.hold_created) — not a per-tenant concept.
type NotificationConfig struct {
	DispatchPollInterval time.Duration // default 15s
	OpsAlertEmail        string
	Email                EmailProviderConfig
}

// ChainConfig configures one self-custody chain. The credentials use v1's
// variable names, so one .env block serves both deployments:
//
//   - APIURL/APIKey: the explorer the deposit watcher lists transactions
//     from — Blockstream (BLOCKSTREAM_API_URL), Etherscan V2
//     (ETHERSCAN_API_URL/KEY, BSCSCAN_API_URL/KEY) or TronGrid
//     (TRONGRID_API_URL/KEY).
//   - RPCURL: EVM chains only — the JSON-RPC node sweeps read balances
//     from and broadcast through (ETHEREUM_RPC_URL, BSC_RPC_URL), as v1's
//     sweeper does. A provider key, if any, is part of the URL (e.g.
//     Alchemy's .../v2/<key>).
//
// All default disabled — self-custody stays off until both a seed is
// loaded and the specific chain is turned on.
type ChainConfig struct {
	Enabled          bool
	APIURL           string
	APIKey           string
	RPCURL           string
	MinConfirmations int
}

// WatcherConfig is the self-custody deposit watcher's operational tuning.
type WatcherConfig struct {
	PollInterval time.Duration // default 30s, matches v1's cadence
	// MaxWatchAge (WATCHER_MAX_WATCH_AGE, default 24h): an address with no
	// payment seen this long after it was issued stops being polled, so
	// abandoned sessions don't spend explorer quota forever.
	MaxWatchAge time.Duration
}

// SweepConfig is the stable-asset batch-sweep policy's tuning (volatile
// assets always sweep immediately — see internal/treasury/sweep.go). This
// volatile/stable split has no v1 equivalent (confirmed absent there); the
// defaults below are this system's own choice, not ported.
type SweepConfig struct {
	// Enabled (SWEEPER_ENABLED, default false) runs the sweeper in the
	// deposit-watcher container (cmd/watcher).
	Enabled bool
	// PollInterval (SWEEP_POLL_INTERVAL, default 1m): how often it looks for
	// due sweeps and follows sent ones; a confirmed deposit also wakes it.
	PollInterval time.Duration
	// MaxAttempts (SWEEP_MAX_ATTEMPTS, default 5): attempts before a failing
	// sweep is left for ops (paged on Telegram).
	MaxAttempts int
	// RetryDelay (SWEEP_RETRY_DELAY, default 10m): wait after a failure.
	RetryDelay time.Duration
	// TronGRPCEndpoint (TRON_GRPC_ENDPOINT, e.g. grpc.trongrid.io:50051)
	// signs and broadcasts Tron sweeps. Reads still go through TRONGRID_API_URL.
	TronGRPCEndpoint string
	// TronGRPCTLS (TRON_GRPC_TLS, default false): TronGrid's public gRPC
	// port is plaintext; set for a provider that serves gRPC over TLS.
	TronGRPCTLS bool
	// StableBalanceThreshold is a decimal string (parsed by
	// internal/treasury, not here, to keep this package free of the
	// decimal dependency) — once a stable-asset address's confirmed,
	// unswept balance reaches this, it's eligible for a batch sweep.
	StableBalanceThreshold string
	// StableTimeBackstop sweeps a stable-asset address regardless of
	// balance once its oldest unswept confirmed deposit is this old.
	StableTimeBackstop time.Duration
}

func (c *Config) IsProduction() bool {
	return c.Environment == "production"
}

// Source abstracts where config values come from. EnvSource (below) is the
// only implementation today; a Vault/AWS-Secrets-Manager-backed Source can
// be added later and passed to Load without touching Config or any of its
// consumers.
type Source interface {
	Get(key string) (value string, ok bool)
}

type EnvSource struct{}

func (EnvSource) Get(key string) (string, bool) {
	return os.LookupEnv(key)
}

// LoadEnv is the normal entry point: loads .env if present (optional — real
// deployments set env vars directly, not via a file) then builds Config
// from the process environment.
func LoadEnv() (*Config, error) {
	_ = godotenv.Load()
	return Load(EnvSource{})
}

// Load builds and validates Config from source. It collects every problem
// found rather than failing on the first one, so a misconfigured
// environment can be fixed in one pass instead of one error at a time.
func Load(source Source) (*Config, error) {
	var errs []string

	environment := stringOrDefault(source, "APP_ENV", "development")
	sandboxMode := boolOrDefault(source, "SANDBOX_MODE", false)
	sandboxCorridors := stringOrDefault(source, "SANDBOX_CORRIDORS", "USDT:SANDBOX:NGN")
	sandboxCollection := stringOrDefault(source, "SANDBOX_COLLECTION_PROVIDER", "sandbox")

	databaseURL := requireString(source, "DATABASE_URL", &errs)
	if environment == "production" && databaseURL == localDevDatabaseURL {
		errs = append(errs, "DATABASE_URL is still the local-dev default from .env.example — set a real value for production")
	}

	tenantSecretEncryptionKeyHex := requireString(source, "TENANT_SECRET_ENCRYPTION_KEY", &errs)
	if environment == "production" && tenantSecretEncryptionKeyHex == localDevTenantSecretEncryptionKey {
		errs = append(errs, "TENANT_SECRET_ENCRYPTION_KEY is still the local-dev default from .env.example — set a real value for production")
	}
	var tenantSecretEncryptionKey []byte
	if tenantSecretEncryptionKeyHex != "" {
		key, err := hex.DecodeString(tenantSecretEncryptionKeyHex)
		if err != nil {
			errs = append(errs, fmt.Sprintf("TENANT_SECRET_ENCRYPTION_KEY: invalid hex: %v", err))
		} else if len(key) != 32 {
			errs = append(errs, fmt.Sprintf("TENANT_SECRET_ENCRYPTION_KEY: must decode to 32 bytes, got %d", len(key)))
		} else {
			tenantSecretEncryptionKey = key
		}
	}

	hmacClockSkew := durationOrDefault(source, "HMAC_CLOCK_SKEW", 5*time.Minute, &errs)
	adminSessionTTL := durationOrDefault(source, "ADMIN_SESSION_TTL", 12*time.Hour, &errs)
	eventbusBatchSize := intOrDefault(source, "EVENTBUS_BATCH_SIZE", 50, &errs)
	eventbusPollInterval := durationOrDefault(source, "EVENTBUS_POLL_INTERVAL", 2*time.Second, &errs)
	outboxRetention := durationOrDefault(source, "OUTBOX_RETENTION", 8760*time.Hour, &errs)
	outboxCleanupInterval := durationOrDefault(source, "OUTBOX_CLEANUP_INTERVAL", 24*time.Hour, &errs)
	auditLogRetention := durationOrDefault(source, "AUDIT_LOG_RETENTION", 8760*time.Hour, &errs)
	auditLogRetentionCheckInterval := durationOrDefault(source, "AUDIT_LOG_RETENTION_CHECK_INTERVAL", 24*time.Hour, &errs)
	httpAddr := stringOrDefault(source, "HTTP_ADDR", ":3700")
	portalAllowedOrigins := originListOrEmpty(source, "PORTAL_ALLOWED_ORIGINS", &errs)
	youverify := YouverifyConfig{
		Enabled: boolOrDefault(source, "YOUVERIFY_ENABLED", false),
		APIURL:  stringOrDefault(source, "YOUVERIFY_API_URL", "https://api.youverify.co"),
		APIKey:  stringOrDefault(source, "YOUVERIFY_API_KEY", ""),
	}
	if youverify.Enabled {
		if strings.TrimSpace(youverify.APIKey) == "" {
			errs = append(errs, "YOUVERIFY_ENABLED requires YOUVERIFY_API_KEY")
		}
		u, err := url.Parse(youverify.APIURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") {
			errs = append(errs, "YOUVERIFY_API_URL must be an HTTPS origin (https://api.youverify.co or https://api.sandbox.youverify.co)")
		}
	}

	nubanKYC := NubanKYCConfig{
		Enabled: boolOrDefault(source, "NUBAN_KYC_ENABLED", false),
		APIURL:  stringOrDefault(source, "NUBAN_KYC_API_URL", "https://api-kycdata.nuban.com.ng"),
		APIKey:  stringOrDefault(source, "NUBAN_KYC_API_KEY", ""),
	}
	if nubanKYC.Enabled {
		if strings.TrimSpace(nubanKYC.APIKey) == "" {
			errs = append(errs, "NUBAN_KYC_ENABLED requires NUBAN_KYC_API_KEY")
		}
		u, err := url.Parse(nubanKYC.APIURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") {
			errs = append(errs, "NUBAN_KYC_API_URL must be an HTTPS origin (e.g. https://api-kycdata.nuban.com.ng)")
		}
	}

	nubanBank := NubanBankConfig{
		APIURL: stringOrDefault(source, "NUBAN_API_URL", "https://app.nuban.com.ng"),
		APIKey: strings.TrimSpace(stringOrDefault(source, "NUBAN_API_KEY", "")),
	}
	if nubanBank.Enabled() {
		u, err := url.Parse(nubanBank.APIURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") {
			errs = append(errs, "NUBAN_API_URL must be an HTTPS origin (e.g. https://app.nuban.com.ng)")
		}
	}

	session := SessionConfig{
		TTLCheckInterval: durationOrDefault(source, "SESSION_TTL_CHECK_INTERVAL", 30*time.Second, &errs),
	}

	rateEngine := RateEngineConfig{
		CoinMarketCapAPIKey: stringOrDefault(source, "COINMARKETCAP_API_KEY", ""),
		FetchInterval:       durationOrDefault(source, "RATE_FETCH_INTERVAL", 30*time.Second, &errs),
		Busha:               loadRateProviderConfig(source, "BUSHA"),
		LiquidRamp:          loadRateProviderConfig(source, "LIQUIDRAMP"),
		Anchor:              loadRateProviderConfig(source, "ANCHOR"),
		CurrentRateInterval: durationOrDefault(source, "RATE_CURRENT_RATE_INTERVAL", 15*time.Minute, &errs),
	}

	// Optional: without them HD (self-custody) wallets stay off. Same names
	// and format as v1.
	hdWalletSeedEncryptionKeyHex := stringOrDefault(source, "HD_SEED_ENCRYPTION_KEY", "")
	var hdWalletSeedEncryptionKey []byte
	if hdWalletSeedEncryptionKeyHex != "" {
		key, err := hex.DecodeString(hdWalletSeedEncryptionKeyHex)
		if err != nil {
			errs = append(errs, fmt.Sprintf("HD_SEED_ENCRYPTION_KEY: invalid hex: %v", err))
		} else if len(key) != 32 {
			errs = append(errs, fmt.Sprintf("HD_SEED_ENCRYPTION_KEY: must decode to 32 bytes, got %d", len(key)))
		} else {
			hdWalletSeedEncryptionKey = key
		}
	}
	hdSeedPhraseEncrypted := strings.TrimSpace(stringOrDefault(source, "HD_SEED_PHRASE_ENCRYPTED", ""))
	if hdSeedPhraseEncrypted != "" && hdWalletSeedEncryptionKeyHex == "" {
		errs = append(errs, "HD_SEED_PHRASE_ENCRYPTED is set but HD_SEED_ENCRYPTION_KEY is not")
	}

	treasury := TreasuryConfig{
		Busha:                     loadCollectionProviderConfig(source, "BUSHA_TREASURY"),
		HDWalletSeedEncryptionKey: hdWalletSeedEncryptionKey,
		HDSeedPhraseEncrypted:     hdSeedPhraseEncrypted,
		Bitcoin:                   loadChainConfig(source, "BITCOIN", 2, &errs),
		Ethereum:                  loadChainConfig(source, "ETHEREUM", 12, &errs),
		BSC:                       loadChainConfig(source, "BSC", 15, &errs),
		Tron:                      loadChainConfig(source, "TRON", 19, &errs),
		Watcher: WatcherConfig{
			PollInterval: durationOrDefault(source, "WATCHER_POLL_INTERVAL", 30*time.Second, &errs),
			MaxWatchAge:  durationOrDefault(source, "WATCHER_MAX_WATCH_AGE", 24*time.Hour, &errs),
		},
		Sweep: SweepConfig{
			Enabled:                boolOrDefault(source, "SWEEPER_ENABLED", false),
			PollInterval:           durationOrDefault(source, "SWEEP_POLL_INTERVAL", time.Minute, &errs),
			MaxAttempts:            intOrDefault(source, "SWEEP_MAX_ATTEMPTS", 5, &errs),
			RetryDelay:             durationOrDefault(source, "SWEEP_RETRY_DELAY", 10*time.Minute, &errs),
			TronGRPCEndpoint:       strings.TrimSpace(stringOrDefault(source, "TRON_GRPC_ENDPOINT", "")),
			TronGRPCTLS:            boolOrDefault(source, "TRON_GRPC_TLS", false),
			StableBalanceThreshold: stringOrDefault(source, "SWEEP_STABLE_BALANCE_THRESHOLD", "1000"),
			StableTimeBackstop:     durationOrDefault(source, "SWEEP_STABLE_TIME_BACKSTOP", 6*time.Hour, &errs),
		},
		TenantWebhookTimeout:    durationOrDefault(source, "TENANT_WEBHOOK_TIMEOUT", 10*time.Second, &errs),
		TenantWebhookMaxRetries: intOrDefault(source, "TENANT_WEBHOOK_MAX_RETRIES", 3, &errs),
	}

	settlement := SettlementConfig{
		CNGN:        loadSettlementProviderConfig(source, "CNGN_SETTLEMENT"),
		Flutterwave: loadSettlementProviderConfig(source, "FLUTTERWAVE_SETTLEMENT"),
		Paystack:    loadSettlementProviderConfig(source, "PAYSTACK_SETTLEMENT"),
		Monnify:     loadSettlementProviderConfig(source, "MONNIFY_SETTLEMENT"),
		HydrogenPay: loadSettlementProviderConfig(source, "HYDROGENPAY_SETTLEMENT"),
		Hyparrow: HyparrowConfig{
			Enabled:          boolOrDefault(source, "HYPARROW_ENABLED", false),
			BaseURL:          stringOrDefault(source, "HYPARROW_BASE_URL", "https://sandbox.hyparrow.cloud/api/v1"),
			APIKey:           stringOrDefault(source, "HYPARROW_API_KEY", ""),
			APISecret:        stringOrDefault(source, "HYPARROW_API_SECRET", ""),
			WebhookSecret:    stringOrDefault(source, "HYPARROW_WEBHOOK_SECRET", ""),
			SenderPhone:      stringOrDefault(source, "HYPARROW_SENDER_PHONE", ""),
			SenderEmail:      stringOrDefault(source, "HYPARROW_SENDER_EMAIL", ""),
			SenderLastname:   stringOrDefault(source, "HYPARROW_SENDER_LASTNAME", ""),
			SenderOthernames: stringOrDefault(source, "HYPARROW_SENDER_OTHERNAMES", ""),
			Timeout:          durationOrDefault(source, "HYPARROW_TIMEOUT", 30*time.Second, &errs),
		},
		Telegram: TelegramConfig{
			Enabled:       boolOrDefault(source, "TELEGRAM_ALERTS_ENABLED", false),
			BotToken:      stringOrDefault(source, "TELEGRAM_BOT_TOKEN", ""),
			ChatID:        stringOrDefault(source, "TELEGRAM_CHAT_ID", ""),
			WebhookSecret: stringOrDefault(source, "TELEGRAM_WEBHOOK_SECRET", ""),
			APIURL:        stringOrDefault(source, "TELEGRAM_API_URL", "https://api.telegram.org"),
		},
		WhatsApp: WhatsAppConfig{
			SettlementEnabled:   boolOrDefault(source, "WHATSAPP_SETTLEMENT_ENABLED", false),
			PhoneNumberID:       stringOrDefault(source, "WHATSAPP_PHONE_NUMBER_ID", ""),
			AccessToken:         stringOrDefault(source, "WHATSAPP_ACCESS_TOKEN", ""),
			GraphVersion:        stringOrDefault(source, "WHATSAPP_GRAPH_VERSION", "v21.0"),
			BaseURL:             stringOrDefault(source, "WHATSAPP_GRAPH_BASE_URL", "https://graph.facebook.com"),
			TemplateName:        stringOrDefault(source, "WHATSAPP_SETTLEMENT_TEMPLATE_NAME", "merchant_settlement"),
			TemplateLang:        stringOrDefault(source, "WHATSAPP_SETTLEMENT_TEMPLATE_LANG", "en"),
			AppSecret:           stringOrDefault(source, "WHATSAPP_APP_SECRET", ""),
			WebhookVerifyToken:  stringOrDefault(source, "WHATSAPP_WEBHOOK_VERIFY_TOKEN", ""),
			ProfitAccountBank:   stringOrDefault(source, "PROFIT_ACCOUNT_BANK", ""),
			ProfitAccountNumber: stringOrDefault(source, "PROFIT_ACCOUNT_NUMBER", ""),
			ProfitAccountName:   stringOrDefault(source, "PROFIT_ACCOUNT_NAME", ""),
		},
		DispatchPollInterval:     durationOrDefault(source, "SETTLEMENT_DISPATCH_POLL_INTERVAL", 3*time.Second, &errs),
		TimeoutCheckPollInterval: durationOrDefault(source, "SETTLEMENT_TIMEOUT_CHECK_POLL_INTERVAL", 60*time.Second, &errs),
	}

	notification := NotificationConfig{
		DispatchPollInterval: durationOrDefault(source, "NOTIFICATION_DISPATCH_POLL_INTERVAL", 15*time.Second, &errs),
		OpsAlertEmail:        stringOrDefault(source, "NOTIFICATION_OPS_ALERT_EMAIL", ""),
		Email:                loadEmailProviderConfig(source, "NOTIFICATION_EMAIL"),
	}

	ledger := LedgerConfig{
		ReconcileInterval: durationOrDefault(source, "LEDGER_RECONCILE_INTERVAL", 5*time.Minute, &errs),
	}

	adminOIDC := AdminOIDCConfig{
		IssuerURL:    stringOrDefault(source, "ADMIN_OIDC_ISSUER_URL", ""),
		ClientID:     stringOrDefault(source, "ADMIN_OIDC_CLIENT_ID", ""),
		ClientSecret: stringOrDefault(source, "ADMIN_OIDC_CLIENT_SECRET", ""),
		RedirectURL:  stringOrDefault(source, "ADMIN_OIDC_REDIRECT_URL", ""),
	}

	if sandboxCollection != "sandbox" && sandboxCollection != "busha" {
		errs = append(errs, "SANDBOX_COLLECTION_PROVIDER must be sandbox or busha")
	}
	if sandboxMode && sandboxCollection == "busha" && !treasury.Busha.Enabled {
		errs = append(errs, "Busha sandbox collection requires BUSHA_TREASURY_ENABLED=true")
	}
	if treasury.Busha.Enabled {
		if strings.TrimSpace(treasury.Busha.APIKey) == "" || strings.TrimSpace(treasury.Busha.WebhookSecret) == "" {
			errs = append(errs, "Busha collection requires BUSHA_TREASURY_API_KEY and BUSHA_TREASURY_WEBHOOK_SECRET")
		}
		u, err := url.Parse(treasury.Busha.APIURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			errs = append(errs, "BUSHA_TREASURY_API_URL must be an HTTPS origin without /v1")
		} else if sandboxMode && u.Host != "api.sandbox.busha.so" {
			errs = append(errs, "sandbox mode requires Busha's sandbox origin https://api.sandbox.busha.so")
		}
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("config: invalid configuration:\n  - %s", strings.Join(errs, "\n  - "))
	}

	return &Config{
		Environment:                    environment,
		SandboxMode:                    sandboxMode,
		SandboxCorridors:               sandboxCorridors,
		SandboxCollectionProvider:      sandboxCollection,
		DatabaseURL:                    databaseURL,
		TenantSecretEncryptionKey:      tenantSecretEncryptionKey,
		HMACClockSkew:                  hmacClockSkew,
		AdminSessionTTL:                adminSessionTTL,
		EventbusBatchSize:              eventbusBatchSize,
		EventbusPollInterval:           eventbusPollInterval,
		OutboxRetention:                outboxRetention,
		OutboxCleanupInterval:          outboxCleanupInterval,
		AuditLogRetention:              auditLogRetention,
		AuditLogRetentionCheckInterval: auditLogRetentionCheckInterval,
		HTTPAddr:                       httpAddr,
		PortalAllowedOrigins:           portalAllowedOrigins,
		Youverify:                      youverify,
		NubanKYC:                       nubanKYC,
		NubanBank:                      nubanBank,
		RateEngine:                     rateEngine,
		Treasury:                       treasury,
		Session:                        session,
		Settlement:                     settlement,
		Notification:                   notification,
		Ledger:                         ledger,
		AdminOIDC:                      adminOIDC,
	}, nil
}

// loadChainConfig reads an optional, disabled-by-default self-custody
// chain's settings. <PREFIX>_ENABLED and <PREFIX>_MIN_CONFIRMATIONS are
// v2's own switches; minConfirmationsDefault matches v1's hardcoded
// per-chain thresholds (BTC 2, ETH 12, BSC 15, TRX 19). The provider
// credentials are read under v1's names (see ChainConfig), with v1's
// defaults.
func loadChainConfig(source Source, prefix string, minConfirmationsDefault int, errs *[]string) ChainConfig {
	var ignored []string // a malformed MIN_CONFIRMATIONS safely falls back to the default, same reasoning loadRateProviderConfig uses
	cc := ChainConfig{
		Enabled:          boolOrDefault(source, prefix+"_ENABLED", false),
		MinConfirmations: intOrDefault(source, prefix+"_MIN_CONFIRMATIONS", minConfirmationsDefault, &ignored),
	}
	switch prefix {
	case "BITCOIN":
		cc.APIURL = stringOrDefault(source, "BLOCKSTREAM_API_URL", "")
	case "ETHEREUM":
		cc.APIURL = stringOrDefault(source, "ETHERSCAN_API_URL", "")
		cc.APIKey = stringOrDefault(source, "ETHERSCAN_API_KEY", "")
		cc.RPCURL = stringOrDefault(source, "ETHEREUM_RPC_URL", "https://eth.llamarpc.com")
	case "BSC":
		// Etherscan V2 serves BSC too, so v1 falls back to the Etherscan key.
		cc.APIURL = stringOrDefault(source, "BSCSCAN_API_URL", "")
		cc.APIKey = stringOrDefault(source, "BSCSCAN_API_KEY", stringOrDefault(source, "ETHERSCAN_API_KEY", ""))
		cc.RPCURL = stringOrDefault(source, "BSC_RPC_URL", "https://bsc-dataseed.binance.org")
	case "TRON":
		cc.APIURL = stringOrDefault(source, "TRONGRID_API_URL", "")
		cc.APIKey = stringOrDefault(source, "TRONGRID_API_KEY", "")
	}
	if cc.Enabled && cc.RPCURL != "" {
		u, err := url.Parse(cc.RPCURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			// Never echo the URL: it may carry the provider key.
			*errs = append(*errs, prefix+"_RPC_URL must be an http(s) URL")
		}
	}
	return cc
}

// loadRateProviderConfig reads an optional, disabled-by-default external
// rate provider's settings. Unlike the required config above, a malformed
// *_RATE_ENABLED value defaulting to "disabled" is safe — these providers
// have no real endpoint wired in yet — so it's not collected as an error.
func loadRateProviderConfig(source Source, prefix string) RateProviderConfig {
	return RateProviderConfig{
		Enabled: boolOrDefault(source, prefix+"_RATE_ENABLED", false),
		APIURL:  stringOrDefault(source, prefix+"_RATE_API_URL", ""),
		APIKey:  stringOrDefault(source, prefix+"_RATE_API_KEY", ""),
	}
}

// loadCollectionProviderConfig reads an optional, disabled-by-default
// external collection provider's settings — same malformed-value-defaults-
// safely reasoning as loadRateProviderConfig, since none of these have a
// real endpoint/webhook scheme wired in yet.
func loadCollectionProviderConfig(source Source, prefix string) CollectionProviderConfig {
	return CollectionProviderConfig{
		Enabled:       boolOrDefault(source, prefix+"_ENABLED", false),
		APIURL:        stringOrDefault(source, prefix+"_API_URL", ""),
		APIKey:        stringOrDefault(source, prefix+"_API_KEY", ""),
		WebhookSecret: stringOrDefault(source, prefix+"_WEBHOOK_SECRET", ""),
	}
}

// loadSettlementProviderConfig reads an optional, disabled-by-default
// external settlement (fiat payout) provider's settings — same
// malformed-value-defaults-safely reasoning as loadCollectionProviderConfig,
// since none of these have a real endpoint/webhook scheme wired in yet.
func loadSettlementProviderConfig(source Source, prefix string) SettlementProviderConfig {
	return SettlementProviderConfig{
		Enabled:       boolOrDefault(source, prefix+"_ENABLED", false),
		APIURL:        stringOrDefault(source, prefix+"_API_URL", ""),
		APIKey:        stringOrDefault(source, prefix+"_API_KEY", ""),
		WebhookSecret: stringOrDefault(source, prefix+"_WEBHOOK_SECRET", ""),
	}
}

func loadEmailProviderConfig(source Source, prefix string) EmailProviderConfig {
	return EmailProviderConfig{
		Enabled:     boolOrDefault(source, prefix+"_ENABLED", false),
		Provider:    stringOrDefault(source, prefix+"_PROVIDER", ""),
		APIURL:      stringOrDefault(source, prefix+"_API_URL", ""),
		FromName:    stringOrDefault(source, prefix+"_FROM_NAME", ""),
		APIKey:      stringOrDefault(source, prefix+"_API_KEY", ""),
		FromAddress: stringOrDefault(source, prefix+"_FROM_ADDRESS", ""),
	}
}

func boolOrDefault(source Source, key string, def bool) bool {
	v, ok := source.Get(key)
	if !ok || v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

func stringOrDefault(source Source, key, def string) string {
	if v, ok := source.Get(key); ok && v != "" {
		return v
	}
	return def
}

// originListOrEmpty parses a comma-separated list of origins
// ("scheme://host[:port]", http or https, no path/query/fragment/
// credentials). A malformed entry is a startup error rather than being
// silently dropped — it's a security allowlist.
func originListOrEmpty(source Source, key string, errs *[]string) []string {
	v, ok := source.Get(key)
	if !ok || strings.TrimSpace(v) == "" {
		return nil
	}
	var out []string
	for _, raw := range strings.Split(v, ",") {
		raw = strings.TrimRight(strings.TrimSpace(raw), "/")
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" ||
			u.Path != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			*errs = append(*errs, fmt.Sprintf("%s: invalid origin %q (want scheme://host[:port])", key, raw))
			continue
		}
		out = append(out, strings.ToLower(u.Scheme+"://"+u.Host))
	}
	return out
}

func requireString(source Source, key string, errs *[]string) string {
	v, ok := source.Get(key)
	if !ok || v == "" {
		*errs = append(*errs, key+" is required")
		return ""
	}
	return v
}

func durationOrDefault(source Source, key string, def time.Duration, errs *[]string) time.Duration {
	v, ok := source.Get(key)
	if !ok || v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		*errs = append(*errs, fmt.Sprintf("%s: invalid duration %q: %v", key, v, err))
		return def
	}
	return d
}

func intOrDefault(source Source, key string, def int, errs *[]string) int {
	v, ok := source.Get(key)
	if !ok || v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		*errs = append(*errs, fmt.Sprintf("%s: invalid integer %q: %v", key, v, err))
		return def
	}
	return n
}
