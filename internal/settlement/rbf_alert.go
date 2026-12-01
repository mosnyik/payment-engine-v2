package settlement

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/sirfi/payment-engine-v2/internal/platform/db"
	"github.com/sirfi/payment-engine-v2/internal/treasury"
)

// AlertDepositReplaced implements treasury.OpsAlerter: it pages the ops
// Telegram group when a detected Bitcoin payment was replaced by fee and
// the session is waiting on an ops verdict. Without Telegram configured it
// does nothing — the ops email (notification's session.deposit_review)
// still goes out.
func (s *Store) AlertDepositReplaced(ctx context.Context, a treasury.ReplacedDepositAlert) error {
	return alertDepositReplaced(ctx, s.pool, s.telegram, a)
}

// telegramOpsAlerter is the same page for a process without a settlement
// Store — the deposit watcher (cmd/watcher).
type telegramOpsAlerter struct {
	pool     *db.Pool
	telegram *telegramNotifier
}

func (t *telegramOpsAlerter) AlertDepositReplaced(ctx context.Context, a treasury.ReplacedDepositAlert) error {
	return alertDepositReplaced(ctx, t.pool, t.telegram, a)
}

// NewOpsAlerter returns the replace-by-fee Telegram page for the deposit
// watcher, or nil when Telegram alerts aren't configured.
func NewOpsAlerter(pool *db.Pool, cfg TelegramConfig) treasury.OpsAlerter {
	t := newTelegramNotifier(cfg)
	if t == nil {
		return nil
	}
	return &telegramOpsAlerter{pool: pool, telegram: t}
}

func alertDepositReplaced(ctx context.Context, pool *db.Pool, telegram *telegramNotifier, a treasury.ReplacedDepositAlert) error {
	if telegram == nil {
		return nil
	}
	var sessionID uuid.UUID
	err := pool.QueryRow(ctx, `SELECT id FROM sessions WHERE deposit_reservation_id = $1`, a.ReservationID).Scan(&sessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // reservation without a session (e.g. a raw address lease)
	}
	if err != nil {
		return fmt.Errorf("settlement: find session for reservation %s: %w", a.ReservationID, err)
	}
	return telegram.sendMessage(ctx, depositReplacedMessage(sessionID, a), depositReplacedKeyboard(sessionID, a))
}

// depositReplacedKeyboard puts the values ops paste into an explorer or the
// review endpoint on Copy buttons, which copy the exact text on every client.
func depositReplacedKeyboard(sessionID uuid.UUID, a treasury.ReplacedDepositAlert) *telegramKeyboard {
	return &telegramKeyboard{InlineKeyboard: [][]telegramButton{
		{copyButton("Copy original tx", a.OriginalTx), copyButton("Copy replacing tx", a.ReplacementTx)},
		{copyButton("Copy session ID", sessionID.String())},
	}}
}

func depositReplacedMessage(sessionID uuid.UUID, a treasury.ReplacedDepositAlert) string {
	replacement := "does <b>not</b> pay our address — accept is not possible"
	if a.ReplacementAmount != nil {
		replacement = fmt.Sprintf("pays our address <code>%s</code> %s", esc(a.ReplacementAmount.String()), esc(a.CryptoAsset))
	}
	return fmt.Sprintf(`<b>Deposit Replaced (RBF) — Review Required</b>

<b>Session:</b> <code>%s</code>
<b>Address:</b> <code>%s</code> (%s)
<b>Original tx:</b> <code>%s</code>
<b>Original amount:</b> <code>%s</code> %s
<b>Replacing tx:</b> <code>%s</code>
<b>Replacement:</b> %s

Nothing will settle until ops decide:
<code>POST /v2/admin/sessions/%s/deposit-review</code>
<code>{"verdict": "accept" | "reject", "reason": "..."}</code>`,
		esc(sessionID.String()), esc(a.Address), esc(a.CryptoNetwork),
		esc(a.OriginalTx), esc(a.OriginalAmount.String()), esc(a.CryptoAsset),
		esc(a.ReplacementTx), replacement, esc(sessionID.String()))
}
