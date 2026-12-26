// Command ratefetcher is a standalone service, deployed as its own
// container independent of cmd/server (no shared process, no startup-order
// dependency on it — only on Postgres being reachable). It fetches the
// USD/<fiat> rate from Quidax's usdt<fiat> ticker buy price (quidax.go) on a
// fixed interval, falling back to CoinMarketCap (coinmarketcap.go) only when
// Quidax fails, and persists it into provider_rates via
// rate.UpsertProviderRate — the same table/upsert path the main app's own
// in-process rate.FetchJob already uses for other providers (see
// internal/rate/rate.go's package doc comment). Every Quidax failure is
// emailed to RATE_ALERT_EMAIL as a digest (alerts.go). Deliberately does not
// reuse internal/platform/config.Config — that type requires
// TENANT_SECRET_ENCRYPTION_KEY and other main-app secrets this
// single-purpose service has no reason to need.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/notification"
	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/rate"
)

type config struct {
	databaseURL         string
	quidaxAPIURL        string
	coinMarketCapAPIURL string
	coinMarketCapAPIKey string
	fiatCurrency        string
	fetchInterval       time.Duration
	environment         string

	alertEmail          string
	alertDigestInterval time.Duration
	email               notification.EmailProviderConfig
}

func loadConfig() (config, error) {
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		return config{}, fmt.Errorf("ratefetcher: DATABASE_URL is required")
	}

	fetchInterval, err := durationOrDefault("RATEFETCHER_FETCH_INTERVAL", 20*time.Minute)
	if err != nil {
		return config{}, err
	}
	alertDigestInterval, err := durationOrDefault("RATE_ALERT_DIGEST_INTERVAL", 5*time.Minute)
	if err != nil {
		return config{}, err
	}
	emailEnabled, _ := strconv.ParseBool(os.Getenv("NOTIFICATION_EMAIL_ENABLED"))

	return config{
		databaseURL:  databaseURL,
		quidaxAPIURL: stringOrDefault("QUIDAX_API_URL", "https://openapi.quidax.io/exchange-open-api/api/v1"),
		// CoinMarketCap is only the fallback now, so its key is optional
		// here (cmd/server still requires the same key for asset pricing).
		coinMarketCapAPIURL: stringOrDefault("COINMARKETCAP_API_URL", "https://pro-api.coinmarketcap.com"),
		coinMarketCapAPIKey: os.Getenv("COINMARKETCAP_API_KEY"),
		fiatCurrency:        stringOrDefault("RATEFETCHER_FIAT_CURRENCY", "NGN"),
		fetchInterval:       fetchInterval,
		environment:         stringOrDefault("APP_ENV", "development"),

		alertEmail:          os.Getenv("RATE_ALERT_EMAIL"),
		alertDigestInterval: alertDigestInterval,
		// Same NOTIFICATION_EMAIL_* vars cmd/server reads — one Resend
		// setup serves both binaries.
		email: notification.EmailProviderConfig{
			Enabled:     emailEnabled,
			Provider:    os.Getenv("NOTIFICATION_EMAIL_PROVIDER"),
			APIURL:      os.Getenv("NOTIFICATION_EMAIL_API_URL"),
			APIKey:      os.Getenv("NOTIFICATION_EMAIL_API_KEY"),
			FromAddress: os.Getenv("NOTIFICATION_EMAIL_FROM_ADDRESS"),
			FromName:    os.Getenv("NOTIFICATION_EMAIL_FROM_NAME"),
		},
	}, nil
}

func stringOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func durationOrDefault(key string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("ratefetcher: %s: invalid duration %q: %w", key, v, err)
	}
	return d, nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	pool, err := db.Open(ctx, cfg.databaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	// Applies the same migrations/ directory cmd/server does — safe to run
	// concurrently with (or entirely without) that binary having started,
	// since golang-migrate takes a Postgres advisory lock. This is what
	// makes this service genuinely independent: it never needs cmd/server
	// to have run first, only Postgres to be reachable.
	if err := db.Migrate(cfg.databaseURL, "migrations"); err != nil {
		return err
	}
	log.Println("ratefetcher: db connected, migrations applied")

	f := &fetcher{
		primary:      newQuidaxClient(cfg.quidaxAPIURL),
		store:        pgRateStore{pool: pool},
		alerts:       newFailureAlerter(alertSender(cfg), alertRecipients(pool, cfg), cfg.alertDigestInterval, cfg.environment),
		fiatCurrency: cfg.fiatCurrency,
	}
	if cfg.coinMarketCapAPIKey != "" {
		f.fallback = newCoinMarketCapClient(cfg.coinMarketCapAPIURL, cfg.coinMarketCapAPIKey)
	} else {
		log.Println("ratefetcher: COINMARKETCAP_API_KEY not set — no fallback when Quidax fails")
	}

	log.Printf("ratefetcher: fetching %s/USD from quidax every %s", cfg.fiatCurrency, cfg.fetchInterval)
	runFetchLoop(ctx, f, cfg.fetchInterval)

	flushCtx, flushCancel := context.WithTimeout(context.Background(), alertSendTimeout)
	defer flushCancel()
	f.alerts.Flush(flushCtx)
	log.Println("ratefetcher: shutting down")
	return nil
}

// alertSender returns the configured email adapter, or nil (alerts
// disabled, failures only logged) when no working email provider is
// configured — never a startup failure.
func alertSender(cfg config) emailSender {
	p := notification.NewEmailProvider(cfg.email)
	if !p.IsEnabled() {
		log.Println("ratefetcher: NOTIFICATION_EMAIL_* not configured/enabled — quidax failures will only be logged")
		return nil
	}
	log.Printf("ratefetcher: quidax failures will be emailed via %s (digest every %s)", p.Name(), cfg.alertDigestInterval)
	return p
}

// alertRecipients resolves who gets the digest at send time: the
// currency's rate_settings.alert_emails (admin-editable, no restart
// needed), falling back to RATE_ALERT_EMAIL (comma-separated) when that
// list is empty or the DB can't be read — a DB outage is exactly when an
// alert must still go out.
func alertRecipients(pool *db.Pool, cfg config) recipientsFunc {
	envFallback := splitEmails(cfg.alertEmail)
	return func(ctx context.Context) ([]string, error) {
		s, err := rate.LoadSettings(ctx, pool, cfg.fiatCurrency)
		if err != nil {
			log.Printf("ratefetcher: read alert recipients from rate_settings, using RATE_ALERT_EMAIL: %v", err)
			return envFallback, nil
		}
		if len(s.AlertEmails) > 0 {
			return s.AlertEmails, nil
		}
		return envFallback, nil
	}
}

func splitEmails(s string) []string {
	var out []string
	for _, e := range strings.Split(s, ",") {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}

// runFetchLoop fetches immediately (so provider_rates is warm as soon as
// the container is up, same "run once before the first tick" shape
// rate.FetchJob.Run already establishes), then every interval. A single
// failed fetch is logged and never crashes the process — the next tick
// tries again.
func runFetchLoop(ctx context.Context, f *fetcher, interval time.Duration) {
	f.fetchOnce(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			f.fetchOnce(ctx)
		}
	}
}

type rateSource interface {
	FetchUSDFiatRate(ctx context.Context, fiatCurrency string) (decimal.Decimal, error)
}

type rateStore interface {
	Upsert(ctx context.Context, quote rate.Quote, fiatCurrency string) error
	Delete(ctx context.Context, provider, fiatCurrency string) error
}

type pgRateStore struct{ pool *db.Pool }

func (s pgRateStore) Upsert(ctx context.Context, quote rate.Quote, fiatCurrency string) error {
	return rate.UpsertProviderRate(ctx, s.pool, quote, fiatCurrency)
}

func (s pgRateStore) Delete(ctx context.Context, provider, fiatCurrency string) error {
	return rate.DeleteProviderRate(ctx, s.pool, provider, fiatCurrency)
}

type fetcher struct {
	primary      rateSource // Quidax
	fallback     rateSource // CoinMarketCap; nil = no fallback
	store        rateStore
	alerts       *failureAlerter
	fiatCurrency string
}

// fetchOnce stores Quidax's buy price as the "quidax" provider row. When
// Quidax fails it stores CoinMarketCap's rate as the "coinmarketcap" row
// instead and records the failure (with what the fallback did) for the
// email digest. On Quidax success the fallback row is deleted, so it can't
// keep undercutting Quidax in GetBestQuote's lowest-quote selection.
func (f *fetcher) fetchOnce(ctx context.Context) {
	market := "usdt" + strings.ToLower(f.fiatCurrency)

	quidaxRate, quidaxErr := f.primary.FetchUSDFiatRate(ctx, f.fiatCurrency)
	if quidaxErr == nil {
		if err := f.store.Upsert(ctx, rate.Quote{Provider: rate.ProviderQuidax, Rate: quidaxRate, FetchedAt: time.Now()}, f.fiatCurrency); err != nil {
			log.Printf("ratefetcher: store %s quidax rate: %v", f.fiatCurrency, err)
			return
		}
		if err := f.store.Delete(ctx, rate.ProviderCoinMarketCap, f.fiatCurrency); err != nil {
			log.Printf("ratefetcher: clear %s coinmarketcap fallback rate: %v", f.fiatCurrency, err)
		}
		log.Printf("ratefetcher: %s/USD = %s (quidax buy)", f.fiatCurrency, quidaxRate)
		return
	}

	// Shutting down mid-request isn't a Quidax outage.
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}

	failure := quidaxFailure{At: time.Now(), Market: market, Reason: quidaxErr.Error()}
	defer func() { f.alerts.Record(failure) }()

	if f.fallback == nil {
		failure.Fallback = "no fallback configured (COINMARKETCAP_API_KEY unset) — rate NOT updated"
		return
	}
	cmcRate, err := f.fallback.FetchUSDFiatRate(ctx, f.fiatCurrency)
	if err != nil {
		failure.Fallback = fmt.Sprintf("CoinMarketCap failed too: %v — rate NOT updated", err)
		return
	}
	if err := f.store.Upsert(ctx, rate.Quote{Provider: rate.ProviderCoinMarketCap, Rate: cmcRate, FetchedAt: time.Now()}, f.fiatCurrency); err != nil {
		failure.Fallback = fmt.Sprintf("CoinMarketCap succeeded (%s) but storing it failed: %v — rate NOT updated", cmcRate, err)
		return
	}
	failure.Fallback = fmt.Sprintf("CoinMarketCap succeeded (%s)", cmcRate)
	log.Printf("ratefetcher: %s/USD = %s (coinmarketcap fallback)", f.fiatCurrency, cmcRate)
}
