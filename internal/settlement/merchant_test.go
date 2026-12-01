package settlement

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	mathrand "math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/rate"
	"github.com/sirfi/payment-engine-v2/internal/session"
	"github.com/sirfi/payment-engine-v2/internal/treasury"
)

const (
	testWAAppSecret   = "wa-app-secret"
	testWAVerifyToken = "wa-verify-token"
	testWAPhoneID     = "PNID123"
)

// fakeWhatsApp is Meta's Graph API: template sends, plus media lookup and
// download for inbound images/documents.
type fakeWhatsApp struct {
	mu        sync.Mutex
	sent      []map[string]any
	failSend  bool
	failMedia bool
	nextID    int
	url       string
}

func (f *fakeWhatsApp) handler(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer wa-token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v21.0/"+testWAPhoneID+"/messages":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failSend {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Template name does not exist","code":132001}}`))
			return
		}
		f.sent = append(f.sent, body)
		f.nextID++
		_, _ = fmt.Fprintf(w, `{"messages":[{"id":"wamid.%s.%d"}]}`, uuid.NewString()[:8], f.nextID)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/media/"):
		_, _ = w.Write([]byte("JPEG-BYTES"))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v21.0/"):
		f.mu.Lock()
		fail := f.failMedia
		f.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"media not found","code":100}}`))
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/v21.0/")
		_, _ = fmt.Fprintf(w, `{"url":"%s/media/%s","mime_type":"image/jpeg"}`, f.url, id)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeWhatsApp) sends() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.sent...)
}

func (e *testEnv) withWhatsApp(t *testing.T) *fakeWhatsApp {
	t.Helper()
	f := &fakeWhatsApp{}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	e.settlement.whatsapp = newWhatsAppClient(WhatsAppConfig{
		SettlementEnabled: true, PhoneNumberID: testWAPhoneID, AccessToken: "wa-token",
		GraphVersion: "v21.0", BaseURL: srv.URL, TemplateName: "merchant_settlement",
		AppSecret: testWAAppSecret, WebhookVerifyToken: testWAVerifyToken,
		ProfitAccountBank: "Providus Bank", ProfitAccountNumber: "1234567890", ProfitAccountName: "2Settle Ltd",
	})
	return f
}

// randomPhone keeps sender matching from seeing other tests' tenants in
// the shared database.
func randomPhone() string {
	return fmt.Sprintf("+23480%08d", mathrand.Intn(100000000))
}

// enableMerchantMode collects the env's USDT into the tenant's own
// (already registered) Ethereum wallet.
func (e *testEnv) enableMerchantMode(t *testing.T, phone string) {
	t.Helper()
	if _, err := e.settlement.treasuryStore.UpdateMerchantCollection(context.Background(), e.tenantID, treasury.MerchantCollectionUpdate{
		Modes: map[string]string{"USDT": treasury.CollectionModeMerchant}, WhatsAppPhone: &phone,
	}); err != nil {
		t.Fatalf("enable merchant mode: %v", err)
	}
}

type merchantFixture struct {
	env      *testEnv
	provider *fakeSettlementProvider
	tg       *fakeTelegram
	wa       *fakeWhatsApp
	phone    string
	sess     *session.Session
	st       *Settlement
}

// awaitingMerchantPayment drives a merchant-collected session through
// dispatch. configure runs before dispatch (e.g. to make WhatsApp fail).
func awaitingMerchantPayment(t *testing.T, configure func(*merchantFixture)) *merchantFixture {
	t.Helper()
	f := &merchantFixture{provider: &fakeSettlementProvider{name: "merchantnever-" + uuid.NewString()[:6], enabled: true, outcome: OutcomeAccepted, ref: "never"}}
	f.env = setupTestEnv(t, f.provider)
	t.Cleanup(f.env.Cleanup)
	f.tg = f.env.withTelegram(t)
	f.wa = f.env.withWhatsApp(t)
	f.phone = randomPhone()
	f.env.enableMerchantMode(t, f.phone)
	if configure != nil {
		configure(f)
	}

	f.sess = f.env.createDepositConfirmedSessionTo(t, decimal.NewFromInt(99000), decimal.NewFromInt(100), testBankDestination)
	if f.sess.CollectionMode != treasury.CollectionModeMerchant {
		t.Fatalf("expected a merchant session, got %q", f.sess.CollectionMode)
	}
	row := f.env.waitForSettlementRow(t, f.sess.ID)
	f.env.runDispatchOnce(t)
	f.st = f.env.waitForSettlementStatus(t, row.ID, StatusAwaitingMerchantPayment)
	return f
}

func ledgerTxnCount(t *testing.T, env *testEnv, sessionID uuid.UUID) int {
	t.Helper()
	var n int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM ledger_transactions WHERE reference_id = $1`, sessionID).Scan(&n); err != nil {
		t.Fatalf("count ledger transactions: %v", err)
	}
	return n
}

func TestMerchantSettlement_InstructsMerchantInsteadOfPaying(t *testing.T) {
	f := awaitingMerchantPayment(t, nil)
	env, ctx := f.env, context.Background()

	if f.provider.calls != 0 {
		t.Fatalf("a merchant-collected session must never reach a payout provider, got %d dispatches", f.provider.calls)
	}
	if n := ledgerTxnCount(t, env, f.sess.ID); n != 0 {
		t.Fatalf("expected no ledger postings (no money moves through us), got %d", n)
	}
	if !f.st.TenantPayableAmount.Equal(decimal.NewFromInt(99000)) ||
		!f.st.MerchantProfitAmount.Valid || !f.st.MerchantProfitAmount.Decimal.Equal(decimal.NewFromInt(1000)) {
		t.Fatalf("expected payout 99000 and profit 1000, got %s / %+v", f.st.TenantPayableAmount, f.st.MerchantProfitAmount)
	}
	if got, _ := env.session.GetSession(ctx, f.sess.ID); got.Status != session.StatusSettling {
		t.Fatalf("expected the session settling while the merchant pays, got %s", got.Status)
	}
	var reservation string
	if err := env.pool.QueryRow(ctx, `SELECT status FROM treasury_address_reservations WHERE id = $1`, *f.sess.DepositReservationID).Scan(&reservation); err != nil || reservation != "released" {
		t.Fatalf("expected the wallet's reservation released for the next session, got %s (%v)", reservation, err)
	}

	// WhatsApp: the 12-parameter template to the merchant's number.
	sends := f.wa.sends()
	if len(sends) != 1 {
		t.Fatalf("expected one WhatsApp template, got %d", len(sends))
	}
	if sends[0]["to"] != digitsOnly(f.phone) {
		t.Fatalf("expected it sent to %s, got %v", digitsOnly(f.phone), sends[0]["to"])
	}
	tmpl := sends[0]["template"].(map[string]any)
	params := tmpl["components"].([]any)[0].(map[string]any)["parameters"].([]any)
	var got []string
	for _, p := range params {
		got = append(got, p.(map[string]any)["text"].(string))
	}
	var txRef string
	if err := env.pool.QueryRow(ctx, `SELECT tx_reference FROM treasury_deposits WHERE reservation_id = $1`, *f.sess.DepositReservationID).Scan(&txRef); err != nil {
		t.Fatalf("load tx: %v", err)
	}
	want := []string{
		f.sess.ID.String(), "100 USDT", txRef, "https://etherscan.io/tx/" + txRef,
		env.fiat + " 99,000.00", "Ada Obi", "GTBank", "0123456789",
		env.fiat + " 1,000.00", "2Settle Ltd", "Providus Bank", "1234567890",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("template parameters:\n got %q\nwant %q", got, want)
	}
	var messageID *string
	if err := env.pool.QueryRow(ctx, `SELECT merchant_whatsapp_message_id FROM settlements WHERE id = $1`, f.st.ID).Scan(&messageID); err != nil || messageID == nil {
		t.Fatalf("expected the WhatsApp message id stored, got %v (%v)", messageID, err)
	}

	// Ops get the same instruction with the completion button.
	alerts := f.tg.byMethod("sendMessage")
	if len(alerts) != 1 {
		t.Fatalf("expected one Telegram alert, got %d", len(alerts))
	}
	text, _ := alerts[0].Body["text"].(string)
	if !strings.Contains(text, "instruction sent on WhatsApp") || !strings.Contains(text, "do NOT pay the recipient from our balance") {
		t.Fatalf("unexpected alert:\n%s", text)
	}
	if !strings.Contains(fmt.Sprint(alerts[0].Body["reply_markup"]), "settle:"+f.st.ID.String()) {
		t.Fatalf("expected a Settlement completed button, got %v", alerts[0].Body["reply_markup"])
	}

	// The first press completes it: settled, no ledger movement, recorded
	// as a merchant settlement.
	if err := env.settlement.HandleTelegramUpdate(ctx, testTelegramSecret, settleButtonPress(f.st.ID, testTelegramChatID)); err != nil {
		t.Fatalf("press: %v", err)
	}
	env.waitForSettlementStatus(t, f.st.ID, StatusSettled)
	env.waitForSessionStatus(t, f.sess.ID, session.StatusSettled)
	var provider, by string
	if err := env.pool.QueryRow(ctx,
		`SELECT provider_name, provider_payload->>'settled_by' FROM settlement_attempts WHERE settlement_id = $1`, f.st.ID,
	).Scan(&provider, &by); err != nil {
		t.Fatalf("load attempt: %v", err)
	}
	if provider != MerchantProviderName || !strings.Contains(by, "@opsperson") {
		t.Fatalf("expected a merchant attempt by @opsperson, got %s by %s", provider, by)
	}
	if n := ledgerTxnCount(t, env, f.sess.ID); n != 0 {
		t.Fatalf("expected still no ledger postings after completion, got %d", n)
	}
	if _, err := env.settlement.ManualSettle(ctx, f.st.ID, "admin:x"); !errors.Is(err, ErrNotAwaitingManualPayout) {
		t.Fatalf("expected a second completion refused, got %v", err)
	}
}

func TestMerchantSettlement_WhatsAppFailureGoesToTelegram(t *testing.T) {
	f := awaitingMerchantPayment(t, func(f *merchantFixture) { f.wa.failSend = true })

	alerts := f.tg.byMethod("sendMessage")
	if len(alerts) != 1 {
		t.Fatalf("expected one Telegram alert, got %d", len(alerts))
	}
	text, _ := alerts[0].Body["text"].(string)
	for _, want := range []string{"NOT delivered", "Template name does not exist", "Forward this to the merchant", "0123456789", "1,000.00"} {
		if !strings.Contains(text, want) {
			t.Fatalf("expected %q in the fallback alert:\n%s", want, text)
		}
	}
	var messageID *string
	if err := f.env.pool.QueryRow(context.Background(), `SELECT merchant_whatsapp_message_id FROM settlements WHERE id = $1`, f.st.ID).Scan(&messageID); err != nil || messageID != nil {
		t.Fatalf("expected no message id, got %v (%v)", messageID, err)
	}
	if f.provider.calls != 0 {
		t.Fatalf("expected no payout, got %d", f.provider.calls)
	}
}

func TestMerchantProfit(t *testing.T) {
	lock := &rate.Lock{Rate: decimal.NewFromInt(990), AssetPriceUSD: decimal.NewFromInt(1),
		SpreadPercent: decimal.NullDecimal{Decimal: decimal.NewFromInt(1), Valid: true}}
	profit, estimated := merchantProfit(decimal.NewFromInt(100), lock, decimal.NewFromInt(99000))
	if !profit.Equal(decimal.NewFromInt(1000)) || estimated {
		t.Fatalf("expected 1000 exact, got %s estimated=%v", profit, estimated)
	}

	// A 2% spread: market 1000 at rate 980.
	lock2 := &rate.Lock{Rate: decimal.NewFromInt(980), AssetPriceUSD: decimal.NewFromInt(1),
		SpreadPercent: decimal.NullDecimal{Decimal: decimal.NewFromInt(2), Valid: true}}
	if p, _ := merchantProfit(decimal.NewFromInt(100), lock2, decimal.NewFromInt(98000)); !p.Equal(decimal.NewFromInt(2000)) {
		t.Fatalf("2%% spread: expected 2000, got %s", p)
	}

	// No stored spread: 1% assumed and flagged.
	old := &rate.Lock{Rate: decimal.NewFromInt(990), AssetPriceUSD: decimal.NewFromInt(1)}
	if p, est := merchantProfit(decimal.NewFromInt(100), old, decimal.NewFromInt(99000)); !p.Equal(decimal.NewFromInt(1000)) || !est {
		t.Fatalf("expected an estimated 1000, got %s estimated=%v", p, est)
	}

	// Never negative.
	if p, _ := merchantProfit(decimal.NewFromInt(1), lock, decimal.NewFromInt(99000)); !p.IsZero() {
		t.Fatalf("expected 0, got %s", p)
	}
}

func TestFormatMoneyAndTemplateText(t *testing.T) {
	for in, want := range map[string]string{
		"0": "NGN 0.00", "999.5": "NGN 999.50", "1000": "NGN 1,000.00",
		"150000": "NGN 150,000.00", "1234567.891": "NGN 1,234,567.89", "-1500": "NGN -1,500.00",
	} {
		if got := formatMoney("NGN", decimal.RequireFromString(in)); got != want {
			t.Errorf("formatMoney(%s) = %q, want %q", in, got, want)
		}
	}
	if got := templateText("  Ada\n\tObi     Jnr "); got != "Ada Obi Jnr" {
		t.Errorf("templateText collapsed to %q", got)
	}
	if got := templateText("  "); got != "-" {
		t.Errorf("empty templateText = %q", got)
	}
}

// --- inbound replies ---

func signWA(body []byte) string {
	mac := hmac.New(sha256.New, []byte(testWAAppSecret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func waDelivery(t *testing.T, msg map[string]any, senderName string) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"object": "whatsapp_business_account",
		"entry": []any{map[string]any{"changes": []any{map[string]any{
			"field": "messages",
			"value": map[string]any{
				"metadata": map[string]any{"phone_number_id": testWAPhoneID},
				"contacts": []any{map[string]any{"wa_id": msg["from"], "profile": map[string]any{"name": senderName}}},
				"messages": []any{msg},
			},
		}}}},
	})
	if err != nil {
		t.Fatalf("marshal delivery: %v", err)
	}
	return body
}

func TestWhatsAppWebhook_VerificationAndSignature(t *testing.T) {
	env := setupTestEnv(t)
	defer env.Cleanup()

	if err := env.settlement.HandleWhatsAppWebhook(context.Background(), "x", []byte("{}")); !errors.Is(err, ErrWhatsAppDisabled) {
		t.Fatalf("no app secret: expected ErrWhatsAppDisabled, got %v", err)
	}
	if _, ok := env.settlement.VerifyWhatsAppSubscription("subscribe", "", "123"); ok {
		t.Fatal("no verify token configured: the check must be refused")
	}

	env.withWhatsApp(t)
	if challenge, ok := env.settlement.VerifyWhatsAppSubscription("subscribe", testWAVerifyToken, "12345"); !ok || challenge != "12345" {
		t.Fatalf("expected the challenge echoed, got %q %v", challenge, ok)
	}
	if _, ok := env.settlement.VerifyWhatsAppSubscription("subscribe", "wrong", "12345"); ok {
		t.Fatal("a wrong verify token must be refused")
	}
	body := []byte(`{"object":"whatsapp_business_account","entry":[]}`)
	if err := env.settlement.HandleWhatsAppWebhook(context.Background(), "sha256=00", body); !errors.Is(err, ErrInvalidWhatsAppSignature) {
		t.Fatalf("expected ErrInvalidWhatsAppSignature, got %v", err)
	}
	if err := env.settlement.HandleWhatsAppWebhook(context.Background(), signWA(body), body); err != nil {
		t.Fatalf("a correctly signed empty delivery: %v", err)
	}
}

func TestWhatsAppReply_QuotedTextForwardedOnceWithButton(t *testing.T) {
	f := awaitingMerchantPayment(t, nil)
	env, ctx := f.env, context.Background()
	var instructionID string
	if err := env.pool.QueryRow(ctx, `SELECT merchant_whatsapp_message_id FROM settlements WHERE id = $1`, f.st.ID).Scan(&instructionID); err != nil {
		t.Fatalf("load message id: %v", err)
	}
	before := len(f.tg.byMethod("sendMessage"))

	msgID := "wamid.reply." + uuid.NewString()
	body := waDelivery(t, map[string]any{
		"from": digitsOnly(f.phone), "id": msgID, "type": "text",
		"context": map[string]any{"id": instructionID},
		"text":    map[string]any{"body": "Paid both <done> & sent"},
	}, "Ada Stores")
	if err := env.settlement.HandleWhatsAppWebhook(ctx, signWA(body), body); err != nil {
		t.Fatalf("webhook: %v", err)
	}
	sends := f.tg.byMethod("sendMessage")
	if len(sends) != before+1 {
		t.Fatalf("expected the reply forwarded once, got %d new messages", len(sends)-before)
	}
	text, _ := sends[len(sends)-1].Body["text"].(string)
	for _, want := range []string{"Payment evidence from merchant", "Ada Stores (+" + digitsOnly(f.phone) + ")", f.sess.ID.String(), "Paid both &lt;done&gt; &amp; sent"} {
		if !strings.Contains(text, want) {
			t.Fatalf("expected %q in the forwarded reply:\n%s", want, text)
		}
	}
	if !strings.Contains(fmt.Sprint(sends[len(sends)-1].Body["reply_markup"]), "settle:"+f.st.ID.String()) {
		t.Fatalf("expected a Settlement completed button on the forwarded reply")
	}

	// Meta redelivers the same message: not forwarded again.
	if err := env.settlement.HandleWhatsAppWebhook(ctx, signWA(body), body); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	if n := len(f.tg.byMethod("sendMessage")); n != before+1 {
		t.Fatalf("expected the redelivery skipped, got %d new messages", n-before)
	}

	// A press on the forwarded copy completes it, and clears every copy.
	if err := env.settlement.HandleTelegramUpdate(ctx, testTelegramSecret, settleButtonPress(f.st.ID, testTelegramChatID)); err != nil {
		t.Fatalf("press: %v", err)
	}
	env.waitForSettlementStatus(t, f.st.ID, StatusSettled)
	if n := len(f.tg.byMethod("editMessageReplyMarkup")); n < 2 {
		t.Fatalf("expected the instruction and the forwarded reply both cleared, got %d edits", n)
	}
}

func TestWhatsAppReply_PhotoBySenderForwardedAsPhoto(t *testing.T) {
	f := awaitingMerchantPayment(t, nil)
	env, ctx := f.env, context.Background()

	body := waDelivery(t, map[string]any{
		"from": digitsOnly(f.phone), "id": "wamid.photo." + uuid.NewString(), "type": "image",
		"image": map[string]any{"id": "media-1", "caption": "receipt", "mime_type": "image/jpeg"},
	}, "")
	if err := env.settlement.HandleWhatsAppWebhook(ctx, signWA(body), body); err != nil {
		t.Fatalf("webhook: %v", err)
	}
	photos := f.tg.byMethod("sendPhoto")
	if len(photos) != 1 {
		t.Fatalf("expected the photo forwarded with sendPhoto, got %d", len(photos))
	}
	caption, _ := photos[0].Body["caption"].(string)
	if !strings.Contains(caption, f.sess.ID.String()) || !strings.Contains(caption, "receipt") {
		t.Fatalf("unexpected caption:\n%s", caption)
	}
	if photos[0].Body["photo_filename"] != f.sess.ID.String()+"-evidence.jpg" || photos[0].Body["photo_size"] != int64(len("JPEG-BYTES")) {
		t.Fatalf("unexpected file: %v / %v", photos[0].Body["photo_filename"], photos[0].Body["photo_size"])
	}
	if !strings.Contains(fmt.Sprint(photos[0].Body["reply_markup"]), "settle:"+f.st.ID.String()) {
		t.Fatalf("expected the completion button on the photo")
	}

	// Media that can't be downloaded still reaches ops as a note.
	f.wa.failMedia = true
	body = waDelivery(t, map[string]any{
		"from": digitsOnly(f.phone), "id": "wamid.doc." + uuid.NewString(), "type": "document",
		"document": map[string]any{"id": "media-2", "filename": "proof.pdf"},
	}, "")
	if err := env.settlement.HandleWhatsAppWebhook(ctx, signWA(body), body); err != nil {
		t.Fatalf("webhook: %v", err)
	}
	sends := f.tg.byMethod("sendMessage")
	if text, _ := sends[len(sends)-1].Body["text"].(string); !strings.Contains(text, "could not be downloaded") {
		t.Fatalf("expected a could-not-download note, got:\n%s", text)
	}
}

func TestWhatsAppReply_UnmatchedAndFailedForward(t *testing.T) {
	env := setupTestEnv(t)
	defer env.Cleanup()
	tg := env.withTelegram(t)
	env.withWhatsApp(t)
	ctx := context.Background()

	msgID := "wamid.stranger." + uuid.NewString()
	body := waDelivery(t, map[string]any{
		"from": digitsOnly(randomPhone()), "id": msgID, "type": "text", "text": map[string]any{"body": "hello"},
	}, "")

	// Telegram down: the webhook fails so Meta retries, and the message
	// isn't marked forwarded.
	tg.fail = true
	if err := env.settlement.HandleWhatsAppWebhook(ctx, signWA(body), body); err == nil {
		t.Fatal("expected an error while Telegram is down")
	}
	var claimed int
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM whatsapp_inbound_messages WHERE message_id = $1`, msgID).Scan(&claimed); err != nil || claimed != 0 {
		t.Fatalf("expected the claim released for the retry, got %d (%v)", claimed, err)
	}

	tg.fail = false
	if err := env.settlement.HandleWhatsAppWebhook(ctx, signWA(body), body); err != nil {
		t.Fatalf("retry: %v", err)
	}
	sends := tg.byMethod("sendMessage")
	last := sends[len(sends)-1]
	if text, _ := last.Body["text"].(string); !strings.Contains(text, "not matched") || !strings.Contains(text, "hello") {
		t.Fatalf("expected an unmatched forward, got:\n%s", text)
	}
	if last.Body["reply_markup"] != nil {
		t.Fatalf("an unmatched reply must carry no completion button, got %v", last.Body["reply_markup"])
	}
}

func TestBuildTemplateParameters_HasTwelve(t *testing.T) {
	i := merchantInstruction{
		Reference: "ref", FiatCurrency: "NGN", CryptoAsset: "BTC", CryptoNetwork: "bitcoin",
		CryptoAmount: decimal.RequireFromString("0.00015"), TxHashes: []string{"abc"},
		Recipient:    bankDestination{AccountName: "Jane\nSmith", BankCode: "058", AccountNumber: "0987654321"},
		PayoutAmount: decimal.NewFromInt(150000), ProfitAmount: decimal.RequireFromString("1515.15"),
	}
	p := buildTemplateParameters(i)
	if len(p) != 12 {
		t.Fatalf("expected 12 parameters, got %d", len(p))
	}
	if p[1] != "0.00015 BTC" || p[3] != "https://mempool.space/tx/abc" || p[5] != "Jane Smith" || p[6] != "058" || p[9] != "-" {
		t.Fatalf("unexpected parameters %q", p)
	}
}
