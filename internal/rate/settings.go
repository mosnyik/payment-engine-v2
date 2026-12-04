package rate

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/platform/db"
)

// DefaultSpreadPercent applies to a fiat currency with no rate_settings
// row — the same 1% the engine always took off before the spread became
// configurable, so existing currencies price exactly as before until ops
// change it.
var DefaultSpreadPercent = decimal.NewFromInt(1)

// maxAlertEmails bounds alert_emails — it's an ops distribution list, not a
// mailing list.
const maxAlertEmails = 10

var hundred = decimal.NewFromInt(100)

// ErrInvalidSettings wraps every validation failure in UpdateSettings, so
// handlers can map it to 400.
var ErrInvalidSettings = errors.New("rate: invalid settings")

// Settings is one fiat currency's ops-configured rate settings.
type Settings struct {
	FiatCurrency  string
	SpreadPercent decimal.Decimal
	AlertEmails   []string
	// UpdatedAt is zero when no row exists yet and the defaults are in use.
	UpdatedAt time.Time
}

// IsDefault reports whether no rate_settings row exists for this currency.
func (s Settings) IsDefault() bool { return s.UpdatedAt.IsZero() }

func defaultSettings(fiatCurrency string) *Settings {
	return &Settings{FiatCurrency: fiatCurrency, SpreadPercent: DefaultSpreadPercent, AlertEmails: []string{}}
}

// ApplySpread takes spreadPercent% off marketRate — the rate a customer is
// quoted and locked at. Truncated to 6 decimal places, rate_locks.rate's
// scale, so the quoted rate, the in-memory Lock and the stored lock are the
// exact same number (truncated, never rounded up, in the customer's favour).
func ApplySpread(marketRate, spreadPercent decimal.Decimal) decimal.Decimal {
	return marketRate.Sub(marketRate.Mul(spreadPercent).Div(hundred)).Truncate(6)
}

// LoadSettings returns fiatCurrency's settings, or the defaults when no row
// exists. A package function (not only a Store method) so cmd/ratefetcher,
// which has a pool but no Store, reads the same row the same way.
func LoadSettings(ctx context.Context, pool *db.Pool, fiatCurrency string) (*Settings, error) {
	fiatCurrency = normalizeFiat(fiatCurrency)
	s := &Settings{FiatCurrency: fiatCurrency}
	err := pool.QueryRow(ctx,
		`SELECT spread_percent, alert_emails, updated_at FROM rate_settings WHERE fiat_currency = $1`,
		fiatCurrency,
	).Scan(&s.SpreadPercent, &s.AlertEmails, &s.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return defaultSettings(fiatCurrency), nil
	}
	if err != nil {
		return nil, fmt.Errorf("rate: load settings: %w", err)
	}
	if s.AlertEmails == nil {
		s.AlertEmails = []string{}
	}
	return s, nil
}

// GetSettings returns fiatCurrency's settings, or the defaults.
func (s *Store) GetSettings(ctx context.Context, fiatCurrency string) (*Settings, error) {
	return LoadSettings(ctx, s.pool, fiatCurrency)
}

// ListSettings returns every currency that has a rate_settings row.
func (s *Store) ListSettings(ctx context.Context) ([]Settings, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT fiat_currency, spread_percent, alert_emails, updated_at FROM rate_settings ORDER BY fiat_currency`)
	if err != nil {
		return nil, fmt.Errorf("rate: list settings: %w", err)
	}
	defer rows.Close()

	out := []Settings{}
	for rows.Next() {
		var st Settings
		if err := rows.Scan(&st.FiatCurrency, &st.SpreadPercent, &st.AlertEmails, &st.UpdatedAt); err != nil {
			return nil, fmt.Errorf("rate: scan settings: %w", err)
		}
		if st.AlertEmails == nil {
			st.AlertEmails = []string{}
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// UpdateSettings changes the given fields (nil = leave as is), creating the
// row from the defaults if it doesn't exist yet. Alert emails replace the
// whole list; they are trimmed, lower-cased and de-duplicated.
func (s *Store) UpdateSettings(ctx context.Context, fiatCurrency string, spreadPercent *decimal.Decimal, alertEmails *[]string) (*Settings, error) {
	fiatCurrency = normalizeFiat(fiatCurrency)
	if fiatCurrency == "" {
		return nil, fmt.Errorf("%w: fiat currency is required", ErrInvalidSettings)
	}

	current, err := s.GetSettings(ctx, fiatCurrency)
	if err != nil {
		return nil, err
	}
	next := *current

	if spreadPercent != nil {
		if spreadPercent.IsNegative() || spreadPercent.GreaterThanOrEqual(hundred) {
			return nil, fmt.Errorf("%w: spread_percent must be at least 0 and below 100, got %s", ErrInvalidSettings, spreadPercent)
		}
		if spreadPercent.Exponent() < -4 {
			return nil, fmt.Errorf("%w: spread_percent allows at most 4 decimal places, got %s", ErrInvalidSettings, spreadPercent)
		}
		next.SpreadPercent = *spreadPercent
	}
	if alertEmails != nil {
		emails, err := normalizeEmails(*alertEmails)
		if err != nil {
			return nil, err
		}
		next.AlertEmails = emails
	}

	err = s.pool.QueryRow(ctx,
		`INSERT INTO rate_settings (fiat_currency, spread_percent, alert_emails)
		 VALUES ($1, $2, $3)
		 ON CONFLICT (fiat_currency) DO UPDATE SET
		   spread_percent = EXCLUDED.spread_percent,
		   alert_emails = EXCLUDED.alert_emails,
		   updated_at = now()
		 RETURNING updated_at`,
		fiatCurrency, next.SpreadPercent, next.AlertEmails,
	).Scan(&next.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("rate: update settings: %w", err)
	}
	return &next, nil
}

func normalizeEmails(in []string) ([]string, error) {
	seen := map[string]bool{}
	out := []string{}
	for _, raw := range in {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "" || seen[e] {
			continue
		}
		addr, err := mail.ParseAddress(e)
		if err != nil || addr.Address != e || addr.Name != "" {
			return nil, fmt.Errorf("%w: %q is not a valid email address", ErrInvalidSettings, raw)
		}
		seen[e] = true
		out = append(out, e)
	}
	if len(out) > maxAlertEmails {
		return nil, fmt.Errorf("%w: at most %d alert emails, got %d", ErrInvalidSettings, maxAlertEmails, len(out))
	}
	return out, nil
}

func normalizeFiat(c string) string { return strings.ToUpper(strings.TrimSpace(c)) }

// QuotedRate is the customer-facing rate for fiatCurrency: the persisted
// current (market) rate with the configured spread applied. The public
// GET /rate/{fiat} and LockRate both use it, so the quoted rate is exactly
// the rate a transaction locks at.
type QuotedRate struct {
	FiatCurrency  string
	Rate          decimal.Decimal // post-spread
	MarketRate    decimal.Decimal // pre-spread (current_rates)
	SpreadPercent decimal.Decimal
	Provider      string
	ComputedAt    time.Time
}

// GetQuotedRate returns ErrCurrentRateNotComputed (wrapped) when
// CurrentRateJob hasn't run for this currency yet.
func (s *Store) GetQuotedRate(ctx context.Context, fiatCurrency string) (*QuotedRate, error) {
	current, err := s.GetCurrentRate(ctx, fiatCurrency)
	if err != nil {
		return nil, err
	}
	settings, err := s.GetSettings(ctx, fiatCurrency)
	if err != nil {
		return nil, err
	}
	return &QuotedRate{
		FiatCurrency:  current.FiatCurrency,
		Rate:          ApplySpread(current.Rate, settings.SpreadPercent),
		MarketRate:    current.Rate,
		SpreadPercent: settings.SpreadPercent,
		Provider:      current.Provider,
		ComputedAt:    current.ComputedAt,
	}, nil
}
