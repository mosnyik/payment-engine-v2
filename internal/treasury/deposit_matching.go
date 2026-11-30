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
//     follows that hash (see pollOnce).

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

// withinPaymentWindow reports whether tx was mined late enough to belong
// to a reservation made at reservedAt. An unmined tx (zero BlockTime)
// never qualifies — it is matched once it has a block time.
func withinPaymentWindow(tx ChainTransaction, reservedAt time.Time) bool {
	if tx.BlockTime.IsZero() {
		return false
	}
	return !tx.BlockTime.Before(reservedAt.Add(-paymentWindowSkew))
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
		if !a.BlockTime.Equal(b.BlockTime) {
			return a.BlockTime.Before(b.BlockTime)
		}
		return a.TxID < b.TxID
	})
	return out
}

// matchedDepositTx returns the transaction already recorded against a
// reservation, or "" if none. The watcher records at most one per
// reservation, so the earliest row is the match.
func (s *Store) matchedDepositTx(ctx context.Context, reservationID uuid.UUID) (string, error) {
	var txRef string
	err := s.pool.QueryRow(ctx,
		`SELECT tx_reference FROM treasury_deposits WHERE reservation_id = $1 ORDER BY created_at LIMIT 1`,
		reservationID,
	).Scan(&txRef)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("treasury: get matched deposit: %w", err)
	}
	return txRef, nil
}

// claimedTxRefs returns which of txs some reservation has already
// recorded on network — those can never be matched again.
func (s *Store) claimedTxRefs(ctx context.Context, network string, txs []ChainTransaction) (map[string]bool, error) {
	refs := make([]string, 0, len(txs))
	for _, tx := range txs {
		refs = append(refs, tx.TxID)
	}
	rows, err := s.pool.Query(ctx,
		`SELECT tx_reference FROM treasury_deposits WHERE crypto_network = $1 AND tx_reference = ANY($2)`,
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
