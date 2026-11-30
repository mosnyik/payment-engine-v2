package treasury

// Bitcoin replace-by-fee handling (v1→v2 port item #2). The watcher claims
// an unmined Bitcoin payment as soon as it shows up in the mempool inside
// the payment window (deposit_matching.go). Until it is mined, the sender
// can replace it with another transaction spending the same inputs —
// paying us less, or paying someone else entirely. The rule:
//
//  1. Only a payment that was actually replaced counts: the matched
//     transaction has disappeared from the address's listing and another
//     transaction spends one of its inputs. A payment that is merely slow,
//     or that the explorer hasn't indexed yet, is left alone.
//  2. The deposit is marked 'replaced' and the session goes to
//     deposit_review (treasury.deposit_replaced). Nothing settles; ops get
//     paged (Telegram + ops email).
//  3. No reservation ever claims the replacing transaction on its own
//     (claimedTxRefs), not even another session on the same address.
//  4. Ops give the verdict (session.ResolveDepositReview):
//       accepted: only if the replacement pays this address in this asset;
//                 the reservation then follows the replacement through the
//                 normal confirmation path and settles on what it paid.
//       rejected: the session is rejected and the reservation released.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/platform/eventbus"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

var (
	// ErrNoReplacedDeposit means the reservation has no replaced deposit
	// still waiting on a verdict.
	ErrNoReplacedDeposit = errors.New("treasury: no replaced deposit awaiting review")
	// ErrReplacementNotToAddress means ops tried to accept a replacement
	// that doesn't pay the reservation's address in its asset.
	ErrReplacementNotToAddress = errors.New("treasury: replacing transaction does not pay this deposit address")
)

// TxInput is one output a Bitcoin transaction spends.
type TxInput struct {
	TxID string
	Vout uint32
}

// spendChecker is implemented by chain clients that can say which
// transaction spends a given output — today only Blockstream.
type spendChecker interface {
	SpentBy(ctx context.Context, txid string, vout uint32) (spendingTxID string, spent bool, err error)
}

// ReplacedDepositAlert describes a replaced deposit for the ops page.
type ReplacedDepositAlert struct {
	ReservationID     uuid.UUID
	TenantID          uuid.UUID
	CryptoAsset       string
	CryptoNetwork     string
	Address           string
	OriginalTx        string
	OriginalAmount    decimal.Decimal
	ReplacementTx     string
	ReplacementAmount *decimal.Decimal // nil: the replacement doesn't pay this address
}

// OpsAlerter pages ops about a replaced deposit. Best-effort: a failure is
// logged, never fatal — the session is already in deposit_review and the
// ops email goes out through notification regardless.
type OpsAlerter interface {
	AlertDepositReplaced(ctx context.Context, alert ReplacedDepositAlert) error
}

// SetOpsAlerter wires the replace-by-fee ops page (settlement's Telegram).
func (w *Watcher) SetOpsAlerter(a OpsAlerter) {
	w.opsAlerter = a
}

// checkReplaced handles a matched transaction missing from the address's
// listing. It reports true when it found (and recorded) a replacement;
// false means nothing replaced it — the explorer is lagging, or the
// transaction was dropped without a replacement — and the caller waits.
func (w *Watcher) checkReplaced(ctx context.Context, chain wallet.Chain, client chainWatcherClient, r AddressReservation, matched *matchedDeposit, eligible []ChainTransaction) bool {
	if chain != wallet.Bitcoin || matched.Status != "detected" {
		return false // mined past our confirmations, or a chain without RBF
	}
	checker, ok := client.(spendChecker)
	if !ok {
		return false
	}
	var original ChainTransaction
	if err := json.Unmarshal(matched.Payload, &original); err != nil || len(original.Inputs) == 0 {
		return false // recorded before inputs were kept — can't tell
	}

	var replacer string
	for _, in := range original.Inputs {
		spender, spent, err := checker.SpentBy(ctx, in.TxID, in.Vout)
		if err != nil {
			log.Printf("treasury: watcher: check spend of %s:%d for reservation %s: %v", in.TxID, in.Vout, r.ID, err)
			return false
		}
		if spent && spender != "" && spender != matched.TxRef {
			replacer = spender
			break
		}
	}
	if replacer == "" {
		return false
	}

	// What the replacement pays this address in this asset, if anything —
	// eligible is already filtered to the reservation's asset and above dust.
	var replacementAmount *decimal.Decimal
	if tx, ok := findTx(eligible, replacer); ok {
		amt := tx.Amount
		replacementAmount = &amt
	}

	marked, err := w.store.markDepositReplaced(ctx, r.ID, matched.TxRef, replacer, replacementAmount)
	if err != nil {
		log.Printf("treasury: watcher: mark deposit %s replaced: %v", matched.TxRef, err)
		return true
	}
	if !marked {
		return true
	}
	log.Printf("treasury: watcher: deposit %s for reservation %s was replaced by %s; session held for ops review", matched.TxRef, r.ID, replacer)

	switch r.CustodyType {
	case CustodyTypeTenantProvided:
		if w.store.tenantWebhooks != nil {
			if err := w.store.notifyTenant(ctx, r.TenantID, "deposit.replaced", r, original); err != nil {
				log.Printf("treasury: watcher: notify tenant for reservation %s: %v", r.ID, err)
			}
		}
	}
	if w.opsAlerter != nil {
		alert := ReplacedDepositAlert{
			ReservationID:     r.ID,
			TenantID:          r.TenantID,
			CryptoAsset:       r.CryptoAsset,
			CryptoNetwork:     r.CryptoNetwork,
			Address:           r.Address,
			OriginalTx:        matched.TxRef,
			OriginalAmount:    original.Amount,
			ReplacementTx:     replacer,
			ReplacementAmount: replacementAmount,
		}
		if err := w.opsAlerter.AlertDepositReplaced(ctx, alert); err != nil {
			log.Printf("treasury: watcher: ops alert for replaced deposit %s: %v", matched.TxRef, err)
		}
	}
	return true
}

// followReplacedDeposit handles a reservation whose deposit was replaced.
// Awaiting a verdict, it only fills in the replacement's amount if the
// explorer indexed the replacement late. Once ops accepted, it claims the
// replacement for this reservation — the one time the watcher switches
// transactions — and from then on follows it like any other deposit.
func (w *Watcher) followReplacedDeposit(ctx context.Context, chain wallet.Chain, tip int64, r AddressReservation, matched *matchedDeposit, eligible []ChainTransaction) {
	if matched.ReplacedByTx == nil {
		return
	}
	tx, ok := findTx(eligible, *matched.ReplacedByTx)
	if !ok {
		return
	}
	switch {
	case matched.ReviewVerdict == nil:
		if matched.ReplacementAmount == nil {
			if err := w.store.setReplacementAmount(ctx, r.ID, matched.TxRef, tx.Amount); err != nil {
				log.Printf("treasury: watcher: record replacement amount for reservation %s: %v", r.ID, err)
			}
		}
	case *matched.ReviewVerdict == "accepted":
		if _, err := w.recordDeposit(ctx, chain, tip, r, tx); err != nil {
			log.Printf("treasury: watcher: record accepted replacement %s: %v", tx.TxID, err)
		}
	}
}

// markDepositReplaced moves a detected deposit to 'replaced' and publishes
// treasury.deposit_replaced in the same transaction. marked is false when
// the deposit was no longer 'detected' (already handled).
func (s *Store) markDepositReplaced(ctx context.Context, reservationID uuid.UUID, txReference, replacedBy string, replacementAmount *decimal.Decimal) (marked bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("treasury: begin mark replaced: %w", err)
	}
	defer tx.Rollback(ctx)

	var amount decimal.Decimal
	err = tx.QueryRow(ctx,
		`UPDATE treasury_deposits
		 SET status = 'replaced', replaced_by_tx = $3, replaced_at = now(), replacement_amount = $4, updated_at = now()
		 WHERE reservation_id = $1 AND tx_reference = $2 AND status = 'detected'
		 RETURNING amount`,
		reservationID, txReference, replacedBy, replacementAmount,
	).Scan(&amount)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("treasury: mark deposit replaced: %w", err)
	}

	if s.bus != nil {
		payload := map[string]any{
			"tx_reference":   txReference,
			"amount":         amount.String(),
			"replaced_by_tx": replacedBy,
		}
		if replacementAmount != nil {
			payload["replacement_amount"] = replacementAmount.String()
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return false, fmt.Errorf("treasury: marshal deposit_replaced payload: %w", err)
		}
		if err := s.bus.Publish(ctx, tx, eventbus.Event{
			EventType:     "treasury.deposit_replaced",
			AggregateType: "treasury_deposit",
			AggregateID:   reservationID,
			Payload:       body,
		}); err != nil {
			return false, fmt.Errorf("treasury: publish deposit_replaced: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("treasury: commit mark replaced: %w", err)
	}
	return true, nil
}

func (s *Store) setReplacementAmount(ctx context.Context, reservationID uuid.UUID, txReference string, amount decimal.Decimal) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE treasury_deposits SET replacement_amount = $3, updated_at = now()
		 WHERE reservation_id = $1 AND tx_reference = $2 AND status = 'replaced'
		   AND review_verdict IS NULL AND replacement_amount IS NULL`,
		reservationID, txReference, amount,
	)
	if err != nil {
		return fmt.Errorf("treasury: set replacement amount: %w", err)
	}
	return nil
}

// ResolveReplacedDeposit records the ops verdict on a reservation's
// replaced deposit inside the caller's transaction (session commits it
// together with the session transition). Accepting requires the
// replacement to pay this address (ErrReplacementNotToAddress); the watcher
// then claims it on its next poll. Rejecting also releases the reservation.
func (s *Store) ResolveReplacedDeposit(ctx context.Context, tx pgx.Tx, reservationID, adminID uuid.UUID, accept bool, reason string) error {
	var depositID uuid.UUID
	var replacementAmount *decimal.Decimal
	err := tx.QueryRow(ctx,
		`SELECT id, replacement_amount FROM treasury_deposits
		 WHERE reservation_id = $1 AND status = 'replaced' AND review_verdict IS NULL
		 ORDER BY created_at DESC LIMIT 1
		 FOR UPDATE`,
		reservationID,
	).Scan(&depositID, &replacementAmount)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNoReplacedDeposit
	}
	if err != nil {
		return fmt.Errorf("treasury: load replaced deposit: %w", err)
	}
	if accept && replacementAmount == nil {
		return ErrReplacementNotToAddress
	}

	verdict := "rejected"
	if accept {
		verdict = "accepted"
	}
	if _, err := tx.Exec(ctx,
		`UPDATE treasury_deposits
		 SET review_verdict = $2, reviewed_by = $3, review_reason = $4, reviewed_at = now(), updated_at = now()
		 WHERE id = $1`,
		depositID, verdict, adminID, reason,
	); err != nil {
		return fmt.Errorf("treasury: record deposit review verdict: %w", err)
	}

	if !accept {
		if _, err := tx.Exec(ctx,
			`UPDATE treasury_address_reservations SET status = 'released', released_at = now()
			 WHERE id = $1 AND status = 'reserved'`,
			reservationID,
		); err != nil {
			return fmt.Errorf("treasury: release reservation: %w", err)
		}
	}
	return nil
}
