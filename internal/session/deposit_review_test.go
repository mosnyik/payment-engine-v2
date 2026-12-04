package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/compliance"
	"github.com/sirfi/payment-engine-v2/internal/platform/eventbus"
	"github.com/sirfi/payment-engine-v2/internal/session"
	"github.com/sirfi/payment-engine-v2/internal/treasury"
)

// replacedDepositSession creates a pending session and gives its
// reservation a deposit that the watcher has marked replaced by fee —
// replacementAmount nil means the replacement pays some other address.
func replacedDepositSession(t *testing.T, replacementAmount *decimal.Decimal) (*testEnv, *session.Session) {
	t.Helper()
	env := setupTestEnv(t, "always-approve", compliance.Decision{Approved: true, Reason: "ok"})
	sess := env.createSession(t, decimal.NewFromInt(100))
	if _, err := env.pool.Exec(context.Background(),
		`INSERT INTO treasury_deposits
		   (reservation_id, status, crypto_asset, crypto_network, amount, tx_reference, detected_at, replaced_by_tx, replaced_at, replacement_amount)
		 SELECT r.id, 'replaced', r.crypto_asset, r.crypto_network, 0.1, $2, now(), $3, now(), $4
		 FROM treasury_address_reservations r WHERE r.id = $1`,
		*sess.DepositReservationID, "orig-"+uuid.NewString(), "repl-"+uuid.NewString(), replacementAmount,
	); err != nil {
		t.Fatalf("insert replaced deposit: %v", err)
	}
	return env, sess
}

func setSessionStatus(t *testing.T, env *testEnv, id uuid.UUID, status session.Status) {
	t.Helper()
	if _, err := env.pool.Exec(context.Background(), `UPDATE sessions SET status = $2 WHERE id = $1`, id, string(status)); err != nil {
		t.Fatalf("set session status: %v", err)
	}
}

func TestDepositReplaced_HoldsSessionForReview(t *testing.T) {
	env := setupTestEnv(t, "always-approve", compliance.Decision{Approved: true, Reason: "ok"})
	sess := env.createSession(t, decimal.NewFromInt(100))
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go env.bus.Run(runCtx, 50*time.Millisecond)

	publishReservationEvent(t, env, "treasury.deposit_detected", *sess.DepositReservationID)
	waitForStatus(t, env, sess.ID, session.StatusDepositDetected)

	ctx := context.Background()
	tx, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	payload, _ := json.Marshal(map[string]string{"tx_reference": "orig", "replaced_by_tx": "repl", "amount": "0.1"})
	if err := env.bus.Publish(ctx, tx, eventbus.Event{
		EventType: "treasury.deposit_replaced", AggregateType: "treasury_deposit",
		AggregateID: *sess.DepositReservationID, Payload: payload,
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}

	waitForStatus(t, env, sess.ID, session.StatusDepositReview)
	assertOutboxEvent(t, env, "session.deposit_review", sess.ID)

	// A later confirmation of the replaced tx can't move it on.
	publishReservationEvent(t, env, "treasury.deposit_confirmed", *sess.DepositReservationID)
	time.Sleep(150 * time.Millisecond)
	got, err := env.session.GetSession(ctx, sess.ID)
	if err != nil || got.Status != session.StatusDepositReview {
		t.Fatalf("expected the session to stay in deposit_review, got %v %v", got, err)
	}
}

func TestResolveDepositReview_AcceptReturnsToDetected(t *testing.T) {
	amount := decimal.RequireFromString("0.09")
	env, sess := replacedDepositSession(t, &amount)
	setSessionStatus(t, env, sess.ID, session.StatusDepositReview)
	adminID := mustCreateAdmin(t, env)

	resolved, err := env.session.ResolveDepositReview(context.Background(), sess.ID, adminID, true, "replacement pays us")
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if resolved.Status != session.StatusDepositDetected {
		t.Fatalf("expected deposit_detected, got %s", resolved.Status)
	}
	assertOutboxEvent(t, env, "session.deposit_review_accepted", sess.ID)

	var verdict string
	var reviewedBy uuid.UUID
	if err := env.pool.QueryRow(context.Background(),
		`SELECT review_verdict, reviewed_by FROM treasury_deposits WHERE reservation_id = $1`, *sess.DepositReservationID,
	).Scan(&verdict, &reviewedBy); err != nil {
		t.Fatalf("load verdict: %v", err)
	}
	if verdict != "accepted" || reviewedBy != adminID {
		t.Fatalf("expected accepted by %s, got %s by %s", adminID, verdict, reviewedBy)
	}
}

func TestResolveDepositReview_AcceptRefusedWhenReplacementPaysElsewhere(t *testing.T) {
	env, sess := replacedDepositSession(t, nil)
	setSessionStatus(t, env, sess.ID, session.StatusDepositReview)
	adminID := mustCreateAdmin(t, env)

	_, err := env.session.ResolveDepositReview(context.Background(), sess.ID, adminID, true, "try anyway")
	if !errors.Is(err, treasury.ErrReplacementNotToAddress) {
		t.Fatalf("expected ErrReplacementNotToAddress, got %v", err)
	}
	got, _ := env.session.GetSession(context.Background(), sess.ID)
	if got.Status != session.StatusDepositReview {
		t.Fatalf("expected the session to stay in deposit_review, got %s", got.Status)
	}
}

func TestResolveDepositReview_RejectRejectsAndReleases(t *testing.T) {
	env, sess := replacedDepositSession(t, nil)
	setSessionStatus(t, env, sess.ID, session.StatusDepositReview)
	adminID := mustCreateAdmin(t, env)

	resolved, err := env.session.ResolveDepositReview(context.Background(), sess.ID, adminID, false, "payment redirected")
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if resolved.Status != session.StatusRejected {
		t.Fatalf("expected rejected, got %s", resolved.Status)
	}
	assertOutboxEvent(t, env, "session.deposit_rejected", sess.ID)

	var status string
	if err := env.pool.QueryRow(context.Background(),
		`SELECT status FROM treasury_address_reservations WHERE id = $1`, *sess.DepositReservationID,
	).Scan(&status); err != nil {
		t.Fatalf("load reservation: %v", err)
	}
	if status != "released" {
		t.Fatalf("expected the reservation released, got %s", status)
	}
}

func TestResolveDepositReview_NotInReviewErrors(t *testing.T) {
	amount := decimal.RequireFromString("0.09")
	env, sess := replacedDepositSession(t, &amount)
	adminID := mustCreateAdmin(t, env)

	if _, err := env.session.ResolveDepositReview(context.Background(), sess.ID, adminID, true, "x"); !errors.Is(err, session.ErrNotInDepositReview) {
		t.Fatalf("expected ErrNotInDepositReview for a pending session, got %v", err)
	}
}
