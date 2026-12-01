package settlement

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/treasury"
)

func TestDepositReplacedAlert_CopyButtons(t *testing.T) {
	sessionID := uuid.New()
	amt := decimal.RequireFromString("0.0009")
	a := treasury.ReplacedDepositAlert{
		CryptoAsset: "BTC", CryptoNetwork: "bitcoin", Address: "bc1qexample",
		OriginalTx: "orig<tx>", OriginalAmount: decimal.RequireFromString("0.001"),
		ReplacementTx: "repl&tx", ReplacementAmount: &amt,
	}

	b, err := json.Marshal(depositReplacedKeyboard(sessionID, a))
	if err != nil {
		t.Fatalf("marshal keyboard: %v", err)
	}
	var kb struct {
		InlineKeyboard [][]struct {
			Text     string `json:"text"`
			CopyText struct {
				Text string `json:"text"`
			} `json:"copy_text"`
		} `json:"inline_keyboard"`
	}
	if err := json.Unmarshal(b, &kb); err != nil {
		t.Fatalf("unmarshal keyboard: %v", err)
	}
	got := map[string]string{}
	for _, row := range kb.InlineKeyboard {
		for _, btn := range row {
			got[btn.Text] = btn.CopyText.Text
		}
	}
	// copy_text is plain text: the raw values, never HTML-escaped.
	want := map[string]string{
		"Copy original tx":  "orig<tx>",
		"Copy replacing tx": "repl&tx",
		"Copy session ID":   sessionID.String(),
	}
	for label, value := range want {
		if got[label] != value {
			t.Errorf("%s: got %q, want %q", label, got[label], value)
		}
	}

	// The message body still shows them, escaped for Telegram HTML.
	msg := depositReplacedMessage(sessionID, a)
	if !strings.Contains(msg, "<code>orig&lt;tx&gt;</code>") || !strings.Contains(msg, "<code>repl&amp;tx</code>") {
		t.Errorf("message missing escaped tx hashes:\n%s", msg)
	}
}
