package settlement

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/ledger"
	"github.com/sirfi/payment-engine-v2/internal/session"
)

const (
	testChatA = "-1001111111111"
	testChatB = "-1002222222222"
)

func TestParseChatIDs(t *testing.T) {
	cases := map[string][]string{
		"":                       nil,
		"-100":                   {"-100"},
		" -100 , -200 ,, -100 ,": {"-100", "-200"},
	}
	for in, want := range cases {
		if got := parseChatIDs(in); !reflect.DeepEqual(got, want) {
			t.Errorf("parseChatIDs(%q) = %v, want %v", in, got, want)
		}
	}
	if newTelegramNotifier(TelegramConfig{Enabled: true, BotToken: "x", ChatID: " , "}) != nil {
		t.Error("expected no notifier when TELEGRAM_CHAT_ID has no real ids")
	}
}

// pressFrom is a "Settlement completed" press on message msgID in chatID
// by Telegram user userID.
func pressFrom(settlementID uuid.UUID, chatID string, msgID int64, userID int) []byte {
	return []byte(fmt.Sprintf(`{"update_id":1,"callback_query":{"id":"cb-%d","data":"settle:%s","from":{"id":%d,"username":"ops%d"},"message":{"message_id":%d,"chat":{"id":%s}}}}`,
		userID, settlementID, userID, userID, msgID, chatID))
}

// alertIn returns the manual-payout alert's message id in chatID.
func alertIn(t *testing.T, env *testEnv, settlementID uuid.UUID, chatID string) int64 {
	t.Helper()
	var msgID int64
	if err := env.pool.QueryRow(context.Background(),
		`SELECT message_id FROM settlement_telegram_messages WHERE settlement_id = $1 AND chat_id = $2::bigint`,
		settlementID, chatID,
	).Scan(&msgID); err != nil {
		t.Fatalf("no recorded alert for chat %s: %v", chatID, err)
	}
	return msgID
}

// awaitingManualPayout drives a settlement to awaiting_manual_payout with
// the alert posted to chats.
func awaitingManualPayout(t *testing.T, name, chats string) (*testEnv, *fakeTelegram, *Settlement, *session.Session) {
	t.Helper()
	provider := &fakeSettlementProvider{name: name, enabled: true, outcome: OutcomeRejectedTerminal, reason: "invalid account"}
	env := setupTestEnv(t, provider)
	t.Cleanup(env.Cleanup)
	tg := env.withTelegramChats(t, chats)
	sess := env.createDepositConfirmedSessionTo(t, decimal.NewFromInt(99000), decimal.NewFromInt(100), testBankDestination)
	st := env.waitForSettlementRow(t, sess.ID)
	env.runDispatchOnce(t)
	st = env.waitForSettlementStatus(t, st.ID, StatusAwaitingManualPayout)
	return env, tg, st, sess
}

func TestManualPayout_AlertGoesToEveryChat(t *testing.T) {
	env, tg, st, _ := awaitingManualPayout(t, "multichatalert", testChatA+","+testChatB)

	sends := tg.byMethod("sendMessage")
	if len(sends) != 2 {
		t.Fatalf("expected the alert in both chats, got %d sends", len(sends))
	}
	got := map[string]bool{fmt.Sprint(sends[0].Body["chat_id"]): true, fmt.Sprint(sends[1].Body["chat_id"]): true}
	if !got[testChatA] || !got[testChatB] {
		t.Fatalf("expected sends to %s and %s, got %v", testChatA, testChatB, got)
	}
	alertIn(t, env, st.ID, testChatA)
	alertIn(t, env, st.ID, testChatB)
}

// One chat down must not fail the hand-off while another chat holds a live
// "Settlement completed" button.
func TestManualPayout_OneChatDownStillHandsOff(t *testing.T) {
	provider := &fakeSettlementProvider{name: "multichatpartial", enabled: true, outcome: OutcomeRejectedTerminal, reason: "invalid account"}
	env := setupTestEnv(t, provider)
	defer env.Cleanup()
	tg := env.withTelegramChats(t, testChatA+","+testChatB)
	tg.failChats[testChatA] = true

	sess := env.createDepositConfirmedSessionTo(t, decimal.NewFromInt(99000), decimal.NewFromInt(100), testBankDestination)
	st := env.waitForSettlementRow(t, sess.ID)
	env.runDispatchOnce(t)
	env.waitForSettlementStatus(t, st.ID, StatusAwaitingManualPayout)
	alertIn(t, env, st.ID, testChatB)
}

func TestManualPayout_FirstPressWinsAndClearsEveryChat(t *testing.T) {
	env, tg, st, sess := awaitingManualPayout(t, "multichatfirst", testChatA+","+testChatB)
	ctx := context.Background()
	msgA, msgB := alertIn(t, env, st.ID, testChatA), alertIn(t, env, st.ID, testChatB)

	// Chat B presses first.
	if err := env.settlement.HandleTelegramUpdate(ctx, testTelegramSecret, pressFrom(st.ID, testChatB, msgB, 201)); err != nil {
		t.Fatalf("press in chat B: %v", err)
	}
	env.waitForSettlementStatus(t, st.ID, StatusSettled)
	env.waitForSessionStatus(t, sess.ID, session.StatusSettled)

	cleared := map[string]bool{}
	for _, c := range tg.byMethod("editMessageReplyMarkup") {
		chat, _ := c.Body["chat_id"].(float64)
		msg, _ := c.Body["message_id"].(float64)
		cleared[fmt.Sprintf("%d/%d", int64(chat), int64(msg))] = true
	}
	for _, want := range []string{fmt.Sprintf("%s/%d", testChatA, msgA), fmt.Sprintf("%s/%d", testChatB, msgB)} {
		if !cleared[want] {
			t.Fatalf("expected the button cleared on %s, cleared: %v", want, cleared)
		}
	}

	// Chat A's stale copy is refused and told who completed it.
	answersBefore := len(tg.byMethod("answerCallbackQuery"))
	if err := env.settlement.HandleTelegramUpdate(ctx, testTelegramSecret, pressFrom(st.ID, testChatA, msgA, 101)); err != nil {
		t.Fatalf("press in chat A: %v", err)
	}
	answers := tg.byMethod("answerCallbackQuery")
	if len(answers) != answersBefore+1 {
		t.Fatalf("expected the late press answered, got %d answers", len(answers)-answersBefore)
	}
	last := answers[len(answers)-1].Body
	if text, _ := last["text"].(string); last["show_alert"] != true || !strings.Contains(text, "Already marked completed by telegram:201 (@ops201)") {
		t.Fatalf("expected a refusal naming the first presser, got %v", last)
	}

	var attempts int
	if err := env.pool.QueryRow(ctx,
		`SELECT count(*) FROM settlement_attempts WHERE settlement_id = $1 AND provider_name = $2`, st.ID, ManualProviderName,
	).Scan(&attempts); err != nil {
		t.Fatalf("count manual attempts: %v", err)
	}
	if attempts != 1 {
		t.Fatalf("expected exactly one manual settlement, got %d", attempts)
	}
}

// Ops in different chats press at the same moment: exactly one press
// settles, nothing is recorded twice, and the ledger moves once.
func TestManualPayout_ConcurrentPressesSettleOnce(t *testing.T) {
	env, _, st, _ := awaitingManualPayout(t, "multichatrace", testChatA+","+testChatB)
	ctx := context.Background()
	msgA, msgB := alertIn(t, env, st.ID, testChatA), alertIn(t, env, st.ID, testChatB)

	const presses = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < presses; i++ {
		chat, msg := testChatA, msgA
		if i%2 == 1 {
			chat, msg = testChatB, msgB
		}
		wg.Add(1)
		go func(i int, chat string, msg int64) {
			defer wg.Done()
			<-start
			if err := env.settlement.HandleTelegramUpdate(ctx, testTelegramSecret, pressFrom(st.ID, chat, msg, 300+i)); err != nil {
				t.Errorf("press %d: %v", i, err)
			}
		}(i, chat, msg)
	}
	close(start)
	wg.Wait()

	env.waitForSettlementStatus(t, st.ID, StatusSettled)

	var attempts int
	var settledBy string
	if err := env.pool.QueryRow(ctx,
		`SELECT count(*), max(provider_payload->>'settled_by') FROM settlement_attempts WHERE settlement_id = $1 AND provider_name = $2`,
		st.ID, ManualProviderName,
	).Scan(&attempts, &settledBy); err != nil {
		t.Fatalf("count manual attempts: %v", err)
	}
	if attempts != 1 || settledBy == "" {
		t.Fatalf("expected exactly one manual settlement, got %d (settled_by %q)", attempts, settledBy)
	}

	l := ledger.New(env.pool)
	tid := env.tenantID
	if bal := env.balance(t, l, &tid, "tenant_payable", env.fiat, "fiat"); !bal.IsZero() {
		t.Fatalf("tenant_payable: expected 0 after one manual settlement, got %s", bal)
	}
	if bal := env.balance(t, l, nil, "treasury_fiat_operating", env.fiat, "fiat"); !bal.Equal(decimal.NewFromInt(-99000)) {
		t.Fatalf("treasury_fiat_operating: expected -99000 (paid once), got %s", bal)
	}
}

func TestManualPayout_PressFromUnlistedChatRefused(t *testing.T) {
	env, _, st, _ := awaitingManualPayout(t, "multichatforeign", testChatA+","+testChatB)
	ctx := context.Background()
	if err := env.settlement.HandleTelegramUpdate(ctx, testTelegramSecret, pressFrom(st.ID, "-1009999999999", 1, 400)); err != nil {
		t.Fatalf("foreign press: %v", err)
	}
	if got, _ := env.settlement.GetSettlement(ctx, st.ID); got.Status != StatusAwaitingManualPayout {
		t.Fatalf("a press from an unlisted chat must not settle, got %s", got.Status)
	}
}
