package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/compliance"
	"github.com/sirfi/payment-engine-v2/internal/corridor"
	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/session"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// fakeVerifier stands in for settlement's payout-destination check.
type fakeVerifier struct {
	name   string
	err    error
	called int
}

func (f *fakeVerifier) VerifyPayoutDestination(ctx context.Context, fiatCurrency string, requiredFields []string, destination json.RawMessage) (string, error) {
	f.called++
	return f.name, f.err
}

func (e *testEnv) createSessionWith(t *testing.T, description string) (*session.Session, error) {
	t.Helper()
	return e.session.CreateSession(context.Background(), e.tenantID, "USDT", string(wallet.Ethereum), e.fiatCurrency(t), decimal.NewFromInt(100), nil, description)
}

func countSessions(t *testing.T, pool *db.Pool, env *testEnv) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM sessions WHERE tenant_id = $1`, env.tenantID).Scan(&n); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	return n
}

func TestCreateSession_StoresTrimmedDescription(t *testing.T) {
	env := setupTestEnv(t, "always-approve", compliance.Decision{Approved: true, Reason: "ok"})
	sess, err := env.createSessionWith(t, "  School fees for June  ")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if sess.Description != "School fees for June" {
		t.Fatalf("expected the trimmed description, got %q", sess.Description)
	}
	got, err := env.session.GetSession(context.Background(), sess.ID)
	if err != nil || got.Description != "School fees for June" {
		t.Fatalf("expected the description to round-trip, got %q (%v)", got.Description, err)
	}

	var payload json.RawMessage
	if err := env.pool.QueryRow(context.Background(),
		`SELECT payload FROM outbox_events WHERE event_type = 'session.created' AND aggregate_id = $1`, sess.ID,
	).Scan(&payload); err != nil {
		t.Fatalf("load session.created: %v", err)
	}
	var created map[string]string
	if err := json.Unmarshal(payload, &created); err != nil || created["description"] != "School fees for June" {
		t.Fatalf("expected the description on session.created, got %s", payload)
	}
}

func TestCreateSession_RejectsOverlongDescription(t *testing.T) {
	env := setupTestEnv(t, "always-approve", compliance.Decision{Approved: true, Reason: "ok"})
	if _, err := env.createSessionWith(t, strings.Repeat("é", session.MaxDescriptionLength)); err != nil {
		t.Fatalf("255 characters (multi-byte) must be accepted: %v", err)
	}
	_, err := env.createSessionWith(t, strings.Repeat("a", session.MaxDescriptionLength+1))
	if !errors.Is(err, session.ErrInvalidDescription) {
		t.Fatalf("expected ErrInvalidDescription, got %v", err)
	}
}

func TestCreateSession_RecordsVerifiedAccountName(t *testing.T) {
	env := setupTestEnv(t, "always-approve", compliance.Decision{Approved: true, Reason: "ok"})
	v := &fakeVerifier{name: "ADA OBI"}
	env.session.SetDestinationVerifier(v)

	sess, err := env.createSessionWith(t, "")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if v.called != 1 || sess.PayoutAccountName != "ADA OBI" {
		t.Fatalf("expected the verified account name stored, got %q (verifier called %d)", sess.PayoutAccountName, v.called)
	}
}

// A destination the bank definitely can't pay is refused before any
// session (or deposit address) exists.
func TestCreateSession_RefusedWhenDestinationFailsVerification(t *testing.T) {
	env := setupTestEnv(t, "always-approve", compliance.Decision{Approved: true, Reason: "ok"})
	env.session.SetDestinationVerifier(&fakeVerifier{err: fmt.Errorf("%w: account not found", corridor.ErrDestinationInvalid)})

	before := countSessions(t, env.pool, env)
	_, err := env.createSessionWith(t, "")
	if !errors.Is(err, session.ErrInvalidDestination) {
		t.Fatalf("expected ErrInvalidDestination, got %v", err)
	}
	if after := countSessions(t, env.pool, env); after != before {
		t.Fatalf("expected no session created, count went %d -> %d", before, after)
	}
}
