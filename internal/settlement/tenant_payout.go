package settlement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/platform/eventbus"
	"github.com/sirfi/payment-engine-v2/internal/rate"
	"github.com/sirfi/payment-engine-v2/internal/session"
	"github.com/sirfi/payment-engine-v2/internal/treasury"
)

// Tenant payout: a session whose crypto went to the tenant — the wallet it
// registered, or an HD address of the parent mnemonic it gave us (swept to
// its parent wallet) — is never paid out by us. The settlement waits in
// awaiting_tenant_payout; the tenant's webhook says what to pay the
// recipient and what it owes us (our spread, to the profit account, same as
// a merchant), and the tenant reports the outcome through
// POST /v2/sessions/{id}/payout. "paid" settles the session; "failed" is
// recorded, pages ops by email, and the settlement keeps waiting for a
// successful report. Ops can still complete it (ManualSettle). Nothing is
// posted to the ledger: the crypto was never ours.

// StatusAwaitingTenantPayout: the tenant was told what to pay; it ends when
// the tenant reports it paid (or ops complete it). The session stays
// settling meanwhile.
const StatusAwaitingTenantPayout Status = "awaiting_tenant_payout"

// TenantProviderName is the provider_name on attempt rows for a tenant's
// payout reports.
const TenantProviderName = "tenant"

// Tenant payout report outcomes.
const (
	TenantPayoutPaid   = "paid"
	TenantPayoutFailed = "failed"
)

var (
	// ErrNotAwaitingTenantPayout: the session has no tenant payout waiting
	// — not a tenant-collected session, its deposit isn't confirmed yet, or
	// it's already settled.
	ErrNotAwaitingTenantPayout = errors.New("settlement: no tenant payout is waiting for this session")
	// ErrInvalidPayoutReport: the report itself is malformed.
	ErrInvalidPayoutReport = errors.New("settlement: invalid payout report")
)

func tenantPaidKey(sessionID uuid.UUID) string {
	return fmt.Sprintf("tenant_payout:session_%s:paid", sessionID)
}

// processTenantSettlement replaces the payout pipeline for a
// tenant-collected session: dispatching -> awaiting_tenant_payout (with the
// recipient's amount and our share), session -> settling, and the deposit
// address is freed for the tenant's next session.
func (s *Store) processTenantSettlement(ctx context.Context, st *Settlement, sess *session.Session, cryptoAmount decimal.Decimal, lock *rate.Lock, payout decimal.Decimal) error {
	share, estimated := merchantProfit(cryptoAmount, lock, payout)
	if estimated {
		log.Printf("settlement: %s tenant share estimated (rate lock has no stored spread)", st.ID)
	}
	account := s.whatsappClient().cfg
	fields := map[string]string{
		"collection_mode":               treasury.CollectionModeTenant,
		"fiat_currency":                 sess.FiatCurrency,
		"payout_amount":                 payout.String(),
		"crypto_asset":                  sess.CryptoAsset,
		"crypto_amount":                 cryptoAmount.String(),
		"platform_share_amount":         share.String(),
		"platform_share_estimated":      fmt.Sprint(estimated),
		"platform_share_bank":           account.ProfitAccountBank,
		"platform_share_account_number": account.ProfitAccountNumber,
		"platform_share_account_name":   account.ProfitAccountName,
		"report_path":                   fmt.Sprintf("/v2/sessions/%s/payout", sess.ID),
	}

	transitioned, err := s.transitionSettlementAndPublishWith(ctx, st, StatusDispatching, StatusAwaitingTenantPayout, "settlement.awaiting_tenant_payout", fields, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE settlements SET crypto_asset = $2, crypto_amount = $3, fiat_currency = $4, fiat_value = $5,
			   tenant_payable_amount = $5, merchant_profit_amount = $6, merchant_profit_estimated = $7
			 WHERE id = $1`,
			st.ID, sess.CryptoAsset, cryptoAmount, sess.FiatCurrency, payout, share, estimated,
		)
		return err
	})
	if err != nil {
		return err
	}
	if !transitioned {
		return nil // someone else moved it on
	}
	if sess.Status != session.StatusSettling {
		if _, err := s.sessionStore.TransitionToSettling(ctx, sess.ID); err != nil {
			return fmt.Errorf("settlement: transition session to settling: %w", err)
		}
	}
	// The deposit is confirmed: the tenant's wallet (or HD address) can take
	// the next session while this one waits on the tenant.
	if sess.DepositReservationID != nil {
		if err := s.treasuryStore.ReleaseReservation(ctx, *sess.DepositReservationID); err != nil {
			log.Printf("settlement: %s release tenant reservation: %v", st.ID, err)
		}
	}
	log.Printf("settlement: %s awaiting tenant payout of %s %s (our share %s)", st.ID, payout, sess.FiatCurrency, share)
	return nil
}

// TenantPayoutReport is a tenant's report of its payout to the recipient.
type TenantPayoutReport struct {
	Outcome    string // TenantPayoutPaid or TenantPayoutFailed
	Reference  string // the tenant's transfer reference; required for paid
	Reason     string // why it failed; for failed
	ReportedBy string // audit trail: who reported it (the API key)
}

func (r TenantPayoutReport) validate() error {
	var problems []string
	switch r.Outcome {
	case TenantPayoutPaid:
		if strings.TrimSpace(r.Reference) == "" {
			problems = append(problems, "reference is required when the payout is paid")
		}
	case TenantPayoutFailed:
	default:
		problems = append(problems, fmt.Sprintf("status must be %q or %q", TenantPayoutPaid, TenantPayoutFailed))
	}
	if len(r.Reference) > 255 {
		problems = append(problems, "reference must be at most 255 characters")
	}
	if len(r.Reason) > 500 {
		problems = append(problems, "reason must be at most 500 characters")
	}
	if len(problems) > 0 {
		return fmt.Errorf("%w: %s", ErrInvalidPayoutReport, strings.Join(problems, "; "))
	}
	return nil
}

// TenantPayout returns the settlement of tenantID's session sessionID.
// ErrNotFound when the session isn't the tenant's; ErrNotAwaitingTenantPayout
// when it has no tenant-payout settlement (yet).
func (s *Store) TenantPayout(ctx context.Context, tenantID, sessionID uuid.UUID) (*Settlement, error) {
	sess, err := s.sessionStore.GetSession(ctx, sessionID)
	if errors.Is(err, session.ErrNotFound) || (err == nil && sess.TenantID != tenantID) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if sess.CollectionMode != treasury.CollectionModeTenant {
		return nil, ErrNotAwaitingTenantPayout
	}
	st, err := s.GetSettlementBySession(ctx, sessionID)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrNotAwaitingTenantPayout // the deposit isn't confirmed yet
	}
	return st, err
}

// ReportTenantPayout records a tenant's payout report for its session.
// paid: awaiting_tenant_payout -> settled, the session settles and the
// tenant gets settlement.completed; a second report is refused
// (ErrNotAwaitingTenantPayout). failed: recorded as an attempt, ops are
// emailed and the tenant gets settlement.tenant_payout_failed; the
// settlement keeps waiting for a successful report.
func (s *Store) ReportTenantPayout(ctx context.Context, tenantID, sessionID uuid.UUID, report TenantPayoutReport) (*Settlement, error) {
	report.Reference = strings.TrimSpace(report.Reference)
	report.Reason = strings.TrimSpace(report.Reason)
	if err := report.validate(); err != nil {
		return nil, err
	}
	st, err := s.TenantPayout(ctx, tenantID, sessionID)
	if err != nil {
		return nil, err
	}
	if st.Status != StatusAwaitingTenantPayout {
		return st, fmt.Errorf("%w (status: %s)", ErrNotAwaitingTenantPayout, st.Status)
	}
	if report.Outcome == TenantPayoutFailed {
		return s.recordTenantPayoutFailure(ctx, st, report)
	}

	audit, err := json.Marshal(map[string]string{"reference": report.Reference, "reported_by": report.ReportedBy})
	if err != nil {
		return nil, err
	}
	attemptNumber := st.AttemptCount + 1
	transitioned, err := s.transitionSettlementAndPublishWith(ctx, st, StatusAwaitingTenantPayout, StatusSettled, "settlement.completed",
		map[string]string{"payout_reference": report.Reference},
		func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx,
				`INSERT INTO settlement_attempts (settlement_id, attempt_number, provider_name, idempotency_key, status, provider_reference, provider_payload, resolved_at)
				 VALUES ($1, $2, $3, $4, 'succeeded', $5, $6, now())`,
				st.ID, attemptNumber, TenantProviderName, tenantPaidKey(st.SessionID), report.Reference, audit,
			); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE settlements SET attempt_count = $2 WHERE id = $1`, st.ID, attemptNumber)
			return err
		})
	if err != nil {
		return nil, err
	}
	if !transitioned {
		current, err := s.GetSettlement(ctx, st.ID)
		if err != nil {
			return nil, err
		}
		return current, fmt.Errorf("%w (status: %s)", ErrNotAwaitingTenantPayout, current.Status)
	}
	if err := s.completeSessionSettlement(ctx, st); err != nil {
		return nil, err
	}
	log.Printf("settlement: %s tenant reported its payout paid (%s) via %s", st.ID, report.Reference, report.ReportedBy)
	return s.GetSettlement(ctx, st.ID)
}

// recordTenantPayoutFailure stores a failed-payout report as an attempt and
// publishes settlement.tenant_payout_failed, under a lock on the settlement
// so it can't land after the payout was reported paid.
func (s *Store) recordTenantPayoutFailure(ctx context.Context, st *Settlement, report TenantPayoutReport) (*Settlement, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("settlement: record failed tenant payout: %w", err)
	}
	defer tx.Rollback(ctx) // no-op once committed

	var status string
	var attempts int
	if err := tx.QueryRow(ctx, `SELECT status, attempt_count FROM settlements WHERE id = $1 FOR UPDATE`, st.ID).Scan(&status, &attempts); err != nil {
		return nil, fmt.Errorf("settlement: lock settlement: %w", err)
	}
	if Status(status) != StatusAwaitingTenantPayout {
		return nil, fmt.Errorf("%w (status: %s)", ErrNotAwaitingTenantPayout, status)
	}
	attemptNumber := attempts + 1
	audit, err := json.Marshal(map[string]string{"reference": report.Reference, "reason": report.Reason, "reported_by": report.ReportedBy})
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO settlement_attempts (settlement_id, attempt_number, provider_name, idempotency_key, status, provider_reference, provider_payload, failure_reason, resolved_at)
		 VALUES ($1, $2, $3, $4, 'reported_failed', NULLIF($5, ''), $6, $7, now())`,
		st.ID, attemptNumber, TenantProviderName, fmt.Sprintf("tenant_payout:session_%s:failed_%d", st.SessionID, attemptNumber),
		report.Reference, audit, report.Reason,
	); err != nil {
		return nil, fmt.Errorf("settlement: record failed tenant payout: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE settlements SET attempt_count = $2, updated_at = now() WHERE id = $1`, st.ID, attemptNumber); err != nil {
		return nil, fmt.Errorf("settlement: record failed tenant payout: %w", err)
	}
	if s.bus != nil {
		payload, err := json.Marshal(map[string]string{
			"settlement_id":    st.ID.String(),
			"session_id":       st.SessionID.String(),
			"tenant_id":        st.TenantID.String(),
			"payout_reference": report.Reference,
			"reason":           report.Reason,
		})
		if err != nil {
			return nil, err
		}
		if err := s.bus.Publish(ctx, tx, eventbus.Event{
			EventType:     "settlement.tenant_payout_failed",
			AggregateType: "settlement",
			// One delivery per report: notification dedupes on
			// (aggregate_id, event_type, channel).
			AggregateID: uuid.NewSHA1(st.ID, fmt.Appendf(nil, "failed_%d", attemptNumber)),
			Payload:     payload,
		}); err != nil {
			return nil, fmt.Errorf("settlement: publish tenant payout failure: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("settlement: record failed tenant payout: %w", err)
	}
	log.Printf("settlement: %s tenant reported its payout failed (%s) via %s", st.ID, report.Reason, report.ReportedBy)
	return s.GetSettlement(ctx, st.ID)
}

// TenantPayoutAccount is where tenants (like merchants) pay our share.
func (s *Store) TenantPayoutAccount() (bank, number, name string) {
	cfg := s.whatsappClient().cfg
	return cfg.ProfitAccountBank, cfg.ProfitAccountNumber, cfg.ProfitAccountName
}
