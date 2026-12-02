package settlement

import (
	"context"
	"fmt"

	"github.com/sirfi/payment-engine-v2/internal/treasury"
)

// telegramSweepAlerter pages the ops Telegram chats about sweeps that need
// a person (treasury.SweepAlerter) — used by the deposit watcher, where the
// sweeper runs.
type telegramSweepAlerter struct {
	telegram *telegramNotifier
}

// NewSweepAlerter returns the sweep page, or nil when Telegram alerts
// aren't configured.
func NewSweepAlerter(cfg TelegramConfig) treasury.SweepAlerter {
	t := newTelegramNotifier(cfg)
	if t == nil {
		return nil
	}
	return &telegramSweepAlerter{telegram: t}
}

func (t *telegramSweepAlerter) AlertSweep(ctx context.Context, a treasury.SweepAlert) error {
	keyboard := &telegramKeyboard{InlineKeyboard: [][]telegramButton{
		{copyButton("Copy address", a.Address), copyButton("Copy reservation ID", a.ReservationID.String())},
	}}
	return t.telegram.sendMessage(ctx, sweepAlertMessage(a), keyboard)
}

func sweepAlertMessage(a treasury.SweepAlert) string {
	switch a.Kind {
	case treasury.SweepAlertGasWalletLow:
		return fmt.Sprintf(`<b>Sweep Blocked — Gas Wallet Low</b>

The gas-funding wallet on <b>%s</b> can't pay for the top-up a %s sweep needs.

<b>Deposit address:</b> <code>%s</code>
<b>Error:</b> %s

Fund the %s gas wallet (GET /v2/admin/hd-wallet shows its address). The sweep retries on its own every few minutes and goes through once it's funded.`,
			esc(a.Chain), esc(a.CryptoAsset), esc(a.Address), esc(a.Error), esc(a.Chain))
	default:
		return fmt.Sprintf(`<b>Sweep Failed — Needs Attention</b>

A %s sweep on <b>%s</b> failed %d of %d attempts and will not be retried.

<b>Deposit address:</b> <code>%s</code>
<b>Destination:</b> <code>%s</code>
<b>Reservation:</b> <code>%s</code>
<b>Last error:</b> %s

Check the deposit address on an explorer. Its deposits stay unswept, and the address won't be given to another session until they're swept.`,
			esc(a.CryptoAsset), esc(a.Chain), a.Attempt, a.MaxAttempts,
			esc(a.Address), esc(a.Destination), esc(a.ReservationID.String()), esc(a.Error))
	}
}
