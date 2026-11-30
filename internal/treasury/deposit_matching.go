package treasury

// Per-transaction deposit matching, ported from v1 (payment-engine commit
// e8262e1). Deposit addresses are reused across reservations — a
// tenant-provided wallet always is, and an HD address is handed out again
// once released — so "any transaction at this address" is not proof that
// this reservation was paid. The rules:
//
//  1. Payment window: a transaction counts only if it was mined at or after
//     the reservation was made (minus paymentWindowSkew for clock drift
//     between us and the chain).
//  2. One transaction, one reservation: treasury_deposits is unique on
//     (crypto_network, tx_reference); claimDepositTransition (webhook.go)
//     reports a transaction another reservation already owns.
//  3. First match: rankDepositCandidates puts acceptable amounts (exact,
//     within tolerance, overpaid) ahead of underpaid ones, then the
//     closest amount, then the earliest.
//  4. Settle on what that one transaction delivered — settlement converts
//     the reservation's confirmed amount through the rate lock, so an
//     underpaid deposit settles the smaller fiat value.
//  5. Never switch: once a reservation has a transaction, the watcher only
//     follows that hash (see pollOnce). The one exception is a Bitcoin
//     replace-by-fee replacement ops have accepted (rbf_review.go).
//
// An unmined (mempool) transaction has no block time, so its place in the
// payment window is judged by when the watcher first saw it at the address
// (treasury_tx_sightings) instead.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

// paymentWindowSkew tolerates clock drift between our reserved_at and the
// chain's block timestamps — same 2 minutes v1 uses.
const paymentWindowSkew = 2 * time.Minute

// amountTolerancePercent is how far below the expected amount a deposit may
// fall and still rank as acceptable — v1's 2%.
var amountTolerancePercent = decimal.NewFromInt(2)

type amountMatch int

const (
	amountExact amountMatch = iota
	amountWithinTolerance
	amountOverpaid
	amountUnderpaid
)

func (m amountMatch) acceptable() bool { return m != amountUnderpaid }

// checkAmountMatch classifies amount against expected.
func checkAmountMatch(amount, expected decimal.Decimal) amountMatch {
	switch {
	case amount.Equal(expected):
		return amountExact
	case amount.GreaterThan(expected):
		return amountOverpaid
	case expected.IsPositive() &&
		expected.Sub(amount).Div(expected).Mul(decimal.NewFromInt(100)).LessThanOrEqual(amountTolerancePercent):
		return amountWithinTolerance
	default:
		return amountUnderpaid
	}
}

// matchTime is when tx reached the address for payment-window purposes:
// its block time once mined, otherwise when the watcher first saw it in
// the mempool. Zero when neither is known.
func (tx ChainTransaction) matchTime() time.Time {
	if !tx.BlockTime.IsZero() {
		return tx.BlockTime
	}
	return tx.SeenAt
}

// withinPaymentWindow reports whether tx arrived late enough to belong to
// a reservation made at reservedAt — mined, or (unmined) first seen, at or
// after it. A tx with neither time never qualifies.
func withinPaymentWindow(tx ChainTransaction, reservedAt time.Time) bool {
	t := tx.matchTime()
	if t.IsZero() {
		return false
	}
	return !t.Before(reservedAt.Add(-paymentWindowSkew))
}

// rankDepositCandidates orders candidates best-first: acceptable amounts
// before underpaid, then closest to expected, then earliest mined (then
// txid, so the order is deterministic). With no expected amount, earliest
// wins. The input slice is not modified.
func rankDepositCandidates(candidates []ChainTransaction, expected *decimal.Decimal) []ChainTransaction {
	out := make([]ChainTransaction, len(candidates))
	copy(out, candidates)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if expected != nil {
			aOK := checkAmountMatch(a.Amount, *expected).acceptable()
			bOK := checkAmountMatch(b.Amount, *expected).acceptable()
			if aOK != bOK {
				return aOK
			}
			aDiff := a.Amount.Sub(*expected).Abs()
			bDiff := b.Amount.Sub(*expected).Abs()
			if !aDiff.Equal(bDiff) {
				return aDiff.LessThan(bDiff)
			}
		}
		if at, bt := a.matchTime(), b.matchTime(); !at.Equal(bt) {
			return at.Before(bt)
		}
		return a.TxID < b.TxID
	})
	return out
}

// matchedDeposit is the deposit row a reservation currently follows.
type matchedDeposit struct {
	TxRef             string
	Status            string
	Payload           []byte
	ReplacedByTx      *string
	ReplacementAmount *decimal.Decimal
	ReviewVerdict     *string
}

// currentDeposit returns the deposit a reservation currently follows, or
// nil if it has none. A reservation normally has one row; an accepted
// replace-by-fee replacement adds a newer one, so the latest row is the
// current one.
func (s *Store) currentDeposit(ctx context.Context, reservationID uuid.UUID) (*matchedDeposit, error) {
	var d matchedDeposit
	err := s.pool.QueryRow(ctx,
		`SELECT tx_reference, status, provider_payload, replaced_by_tx, replacement_amount, review_verdict
		 FROM treasury_deposits WHERE reservation_id = $1 ORDER BY created_at DESC, id LIMIT 1`,
		reservationID,
	).Scan(&d.TxRef, &d.Status, &d.Payload, &d.ReplacedByTx, &d.ReplacementAmount, &d.ReviewVerdict)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("treasury: get matched deposit: %w", err)
	}
	return &d, nil
}

// recordSightings notes the first time the watcher saw each of txs at
// address and returns those first-seen times by txid.
func (s *Store) recordSightings(ctx context.Context, network, address string, txs []ChainTransaction) (map[string]time.Time, error) {
	if len(txs) == 0 {
		return map[string]time.Time{}, nil
	}
	refs := make([]string, 0, len(txs))
	for _, tx := range txs {
		refs = append(refs, tx.TxID)
	}
	rows, err := s.pool.Query(ctx,
		`WITH ins AS (
		   INSERT INTO treasury_tx_sightings (crypto_network, address, tx_reference)
		   SELECT $1, $2, unnest($3::text[])
		   ON CONFLICT DO NOTHING
		   RETURNING tx_reference, first_seen_at
		 )
		 SELECT tx_reference, first_seen_at FROM ins
		 UNION ALL
		 SELECT tx_reference, first_seen_at FROM treasury_tx_sightings
		 WHERE crypto_network = $1 AND address = $2 AND tx_reference = ANY($3)`,
		network, address, refs,
	)
	if err != nil {
		return nil, fmt.Errorf("treasury: record tx sightings: %w", err)
	}
	defer rows.Close()
	seen := make(map[string]time.Time, len(refs))
	for rows.Next() {
		var ref string
		var at time.Time
		if err := rows.Scan(&ref, &at); err != nil {
			return nil, fmt.Errorf("treasury: scan tx sighting: %w", err)
		}
		seen[ref] = at
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("treasury: record tx sightings: %w", err)
	}
	return seen, nil
}

// claimedTxRefs returns which of txs some reservation has already
// recorded on network, or which replaced a reservation's deposit (those
// wait on an ops verdict) — none of them can be matched again.
func (s *Store) claimedTxRefs(ctx context.Context, network string, txs []ChainTransaction) (map[string]bool, error) {
	refs := make([]string, 0, len(txs))
	for _, tx := range txs {
		refs = append(refs, tx.TxID)
	}
	rows, err := s.pool.Query(ctx,
		`SELECT tx_reference FROM treasury_deposits WHERE crypto_network = $1 AND tx_reference = ANY($2)
		 UNION
		 SELECT replaced_by_tx FROM treasury_deposits WHERE crypto_network = $1 AND replaced_by_tx = ANY($2)`,
		network, refs,
	)
	if err != nil {
		return nil, fmt.Errorf("treasury: list claimed txs: %w", err)
	}
	defer rows.Close()
	claimed := make(map[string]bool)
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return nil, fmt.Errorf("treasury: scan claimed tx: %w", err)
		}
		claimed[ref] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("treasury: list claimed txs: %w", err)
	}
	return claimed, nil
}
