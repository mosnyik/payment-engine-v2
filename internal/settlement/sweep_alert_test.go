package settlement

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/treasury"
)

func TestSweepAlertMessage_UnrecordedFunds(t *testing.T) {
	expected := decimal.RequireFromString("0.5")
	sessionID := uuid.New()
	a := treasury.SweepAlert{
		Kind: treasury.SweepAlertUnrecordedFunds, Chain: "ethereum", CryptoAsset: "ETH",
		Address: "0xabc", Destination: "0xdef", TxHash: "0xsweep", Amount: decimal.RequireFromString("0.5"),
		ExpiredSessions: []treasury.ExpiredSessionHint{
			{SessionID: sessionID, ExpectedAmount: &expected, ExpiredAt: time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC)},
		},
	}
	msg := sweepAlertMessage(a)
	for _, want := range []string{
		"Unrecorded Funds Swept", "<b>0.5 ETH</b>", "<code>0xabc</code>", "<code>0xdef</code>", "<code>0xsweep</code>",
		"<code>" + sessionID.String() + "</code> — expected 0.5 ETH, expired 2026-12-02 09:30 UTC",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message missing %q:\n%s", want, msg)
		}
	}

	a.ExpiredSessions = nil
	if msg := sweepAlertMessage(a); !strings.Contains(msg, "none found") {
		t.Errorf("expected the no-sessions line, got:\n%s", msg)
	}
}
