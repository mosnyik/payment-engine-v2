package settlement

// Merchant-collection settlement (v1 0d5f4ee). When a session's crypto was
// paid straight into the tenant's own wallet, 2Settle never held it, so the
// recipient must not be paid from our float. Instead the merchant is told
// on WhatsApp to pay:
//   1. the recipient — the payout, to their bank account
//   2. 2Settle       — the exchange spread, to the profit account
// with the deposit tx hash as evidence. The settlement waits in
// awaiting_merchant_payment until ops mark it completed (the Telegram
// button, or POST /v2/admin/settlements/{id}/complete). No ledger entries
// are posted: no money moves through our accounts.
//
// WhatsApp only lets a business start a conversation with an approved
// template, so this sends a Utility template — the same one v1 uses — with
// these 12 body parameters, in order:
//
//	{{1}}  payment reference          (session id)
//	{{2}}  crypto received            0.00015 BTC
//	{{3}}  deposit tx hash            3f9a...c21e
//	{{4}}  explorer link              https://mempool.space/tx/3f9a...
//	{{5}}  recipient amount           NGN 150,000.00
//	{{6}}  recipient account name     Jane Smith
//	{{7}}  recipient bank             GTBank
//	{{8}}  recipient account number   0987654321
//	{{9}}  2Settle profit amount      NGN 1,515.15
//	{{10}} profit account name        2Settle Ltd
//	{{11}} profit bank                Providus Bank
//	{{12}} profit account number      1234567890

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/rate"
	"github.com/sirfi/payment-engine-v2/internal/session"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// StatusAwaitingMerchantPayment: a merchant-collected session's instruction
// went to the merchant; ops mark it completed once the recipient and our
// profit are both paid. The session stays settling meanwhile.
const StatusAwaitingMerchantPayment Status = "awaiting_merchant_payment"

// MerchantProviderName is the provider_name on the attempt row recorded
// when a merchant settlement is marked completed.
const MerchantProviderName = "merchant"

// defaultSpreadPercent stands in for a rate lock made before spreads were
// stored — they all used 1%.
var defaultSpreadPercent = decimal.NewFromInt(1)

// merchantProfit is 2Settle's spread: what the received crypto is worth at
// the market rate (before the spread) minus the recipient's payout. The
// market rate is recovered from the locked rate and its spread; estimated
// is true when the lock predates stored spreads and 1% was assumed.
func merchantProfit(cryptoAmount decimal.Decimal, lock *rate.Lock, payout decimal.Decimal) (profit decimal.Decimal, estimated bool) {
	spread := defaultSpreadPercent
	if lock.SpreadPercent.Valid {
		spread = lock.SpreadPercent.Decimal
	} else {
		estimated = true
	}
	keep := decimal.NewFromInt(1).Sub(spread.Div(decimal.NewFromInt(100)))
	if !keep.IsPositive() || !lock.Rate.IsPositive() {
		return decimal.Zero, true
	}
	marketRate := lock.Rate.Div(keep)
	gross := cryptoAmount.Mul(lock.AssetPriceUSD).Mul(marketRate)
	profit = gross.Sub(payout).Round(2)
	if profit.IsNegative() {
		profit = decimal.Zero
	}
	return profit, estimated
}

// merchantInstruction is everything the merchant (or ops, as a fallback)
// needs to settle one session.
type merchantInstruction struct {
	Reference     string
	FiatCurrency  string
	CryptoAsset   string
	CryptoNetwork string
	CryptoAmount  decimal.Decimal
	TxHashes      []string
	Recipient     bankDestination
	PayoutAmount  decimal.Decimal
	ProfitAmount  decimal.Decimal
	Estimated     bool
	ProfitBank    string
	ProfitNumber  string
	ProfitName    string
	Description   string
}

var explorerTxURL = map[wallet.Chain]string{
	wallet.Bitcoin:  "https://mempool.space/tx/",
	wallet.Ethereum: "https://etherscan.io/tx/",
	wallet.BSC:      "https://bscscan.com/tx/",
	wallet.Tron:     "https://tronscan.org/#/transaction/",
}

func explorerLink(network, txHash string) string {
	chain, _ := wallet.ChainForNetwork(network)
	if base, ok := explorerTxURL[chain]; ok && txHash != "" {
		return base + txHash
	}
	return txHash
}

func (i merchantInstruction) txHash() string {
	if len(i.TxHashes) == 0 {
		return "unknown"
	}
	return strings.Join(i.TxHashes, ", ")
}

func (i merchantInstruction) recipientBank() string {
	if i.Recipient.BankName != "" {
		return i.Recipient.BankName
	}
	return i.Recipient.BankCode
}

// formatMoney is "NGN 150,000.00".
func formatMoney(currency string, amount decimal.Decimal) string {
	s := amount.StringFixed(2)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	whole, frac, _ := strings.Cut(s, ".")
	var b strings.Builder
	for i, r := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if neg {
		return currency + " -" + b.String() + "." + frac
	}
	return currency + " " + b.String() + "." + frac
}

// templateText: WhatsApp template parameters can't contain newlines, tabs
// or more than three spaces in a row, and can't be empty.
func templateText(v string) string {
	v = strings.Join(strings.Fields(v), " ")
	if v == "" {
		return "-"
	}
	return v
}

// buildTemplateParameters returns the 12 body parameters in template order
// (see the file header).
func buildTemplateParameters(i merchantInstruction) []string {
	firstTx := ""
	if len(i.TxHashes) > 0 {
		firstTx = i.TxHashes[0]
	}
	params := []string{
		i.Reference,
		i.CryptoAmount.String() + " " + i.CryptoAsset,
		i.txHash(),
		explorerLink(i.CryptoNetwork, firstTx),
		formatMoney(i.FiatCurrency, i.PayoutAmount),
		i.Recipient.AccountName,
		i.recipientBank(),
		i.Recipient.AccountNumber,
		formatMoney(i.FiatCurrency, i.ProfitAmount),
		i.ProfitName,
		i.ProfitBank,
		i.ProfitNumber,
	}
	for k, p := range params {
		params[k] = templateText(p)
	}
	return params
}

// merchantTelegramMessage is the ops copy of the instruction, with a
// "Settlement completed" button. notDelivered is why WhatsApp didn't carry
// it ("" when it did).
func merchantTelegramMessage(settlementID string, i merchantInstruction, merchantPhone, notDelivered string) (string, *telegramKeyboard) {
	var b strings.Builder
	if notDelivered == "" {
		b.WriteString("<b>Merchant Settlement — instruction sent on WhatsApp</b>\n\n")
	} else {
		b.WriteString("<b>Merchant Settlement Instruction NOT delivered</b>\n\n")
	}
	phone := merchantPhone
	if phone == "" {
		phone = "not set"
	}
	fmt.Fprintf(&b, "<b>Session:</b> <code>%s</code>\n<b>Merchant WhatsApp:</b> %s\n", esc(i.Reference), esc(phone))
	if notDelivered != "" {
		fmt.Fprintf(&b, "<b>Reason:</b> %s\n", esc(notDelivered))
	}
	if i.Description != "" {
		fmt.Fprintf(&b, "<b>Description:</b> %s\n", esc(i.Description))
	}
	firstTx := ""
	if len(i.TxHashes) > 0 {
		firstTx = i.TxHashes[0]
	}
	fmt.Fprintf(&b, "\n<b>Received:</b> %s %s (%s)\n<b>Tx hash:</b> <code>%s</code>\n%s\n",
		esc(i.CryptoAmount.String()), esc(i.CryptoAsset), esc(i.CryptoNetwork), esc(i.txHash()), esc(explorerLink(i.CryptoNetwork, firstTx)))
	fmt.Fprintf(&b, "\n<b>1) Merchant pays recipient:</b> <code>%s</code>\n%s · %s · <code>%s</code>\n",
		esc(formatMoney(i.FiatCurrency, i.PayoutAmount)), esc(i.Recipient.AccountName), esc(i.recipientBank()), esc(i.Recipient.AccountNumber))
	profitNote := ""
	if i.Estimated {
		profitNote = " (estimated: the rate lock has no stored spread, 1% assumed)"
	}
	fmt.Fprintf(&b, "\n<b>2) Merchant pays 2Settle profit:</b> <code>%s</code>%s\n%s · %s · <code>%s</code>\n",
		esc(formatMoney(i.FiatCurrency, i.ProfitAmount)), esc(profitNote), esc(i.ProfitName), esc(i.ProfitBank), esc(i.ProfitNumber))
	if notDelivered != "" {
		b.WriteString("\nForward this to the merchant. ")
	} else {
		b.WriteString("\n")
	}
	b.WriteString("The crypto is in the merchant's wallet — do NOT pay the recipient from our balance. Mark completed once both payments are confirmed.")

	keyboard := &telegramKeyboard{InlineKeyboard: [][]telegramButton{
		{copyButton("Copy tx hash", firstTx), copyButton("Copy session ID", i.Reference)},
		{{Text: "Settlement completed", CallbackData: telegramSettleAction + settlementID}},
	}}
	return b.String(), keyboard
}

// processMerchantSettlement replaces the payout pipeline for a session
// whose crypto went to the tenant's own wallet: dispatching ->
// awaiting_merchant_payment (with the amounts), session -> settling, then
// the instruction goes out on WhatsApp and to the ops Telegram chats.
// Nothing is ever dispatched to a payout provider and nothing is posted to
// the ledger.
func (s *Store) processMerchantSettlement(ctx context.Context, st *Settlement, sess *session.Session, cryptoAmount decimal.Decimal, lock *rate.Lock, payout decimal.Decimal) error {
	profit, estimated := merchantProfit(cryptoAmount, lock, payout)
	if estimated {
		log.Printf("settlement: %s merchant profit estimated (rate lock has no stored spread)", st.ID)
	}

	transitioned, err := s.transitionSettlementAndPublish(ctx, st, StatusDispatching, StatusAwaitingMerchantPayment, "settlement.awaiting_merchant_payment", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE settlements SET crypto_asset = $2, crypto_amount = $3, fiat_currency = $4, fiat_value = $5,
			   tenant_payable_amount = $5, merchant_profit_amount = $6, merchant_profit_estimated = $7
			 WHERE id = $1`,
			st.ID, sess.CryptoAsset, cryptoAmount, sess.FiatCurrency, payout, profit, estimated,
		)
		return err
	})
	if err != nil {
		return err
	}
	if !transitioned {
		return nil // someone else moved it on
	}
	if sess.Status != session.StatusSettling {
		if _, err := s.sessionStore.TransitionToSettling(ctx, sess.ID); err != nil {
			return fmt.Errorf("settlement: transition session to settling: %w", err)
		}
	}
	// The deposit is matched and confirmed, so the merchant's wallet can
	// take the next session's payment while this one waits on the merchant
	// (an address holds one open reservation at a time).
	if sess.DepositReservationID != nil {
		if err := s.treasuryStore.ReleaseReservation(ctx, *sess.DepositReservationID); err != nil {
			log.Printf("settlement: %s release merchant reservation: %v", st.ID, err)
		}
	}
	st.Status = StatusAwaitingMerchantPayment
	st.CryptoAsset, st.CryptoAmount = sess.CryptoAsset, cryptoAmount
	st.FiatCurrency, st.FiatValue, st.TenantPayableAmount = sess.FiatCurrency, payout, payout

	dest, err := parseBankDestination(sess.PayoutDestination)
	if err != nil {
		log.Printf("settlement: %s merchant instruction: %v", st.ID, err)
	}
	if sess.PayoutAccountName != "" {
		dest.AccountName = sess.PayoutAccountName // the name the bank confirmed
	}
	var txs []string
	if sess.DepositReservationID != nil {
		if txs, err = s.treasuryStore.ConfirmedDepositTxRefs(ctx, *sess.DepositReservationID); err != nil {
			log.Printf("settlement: %s merchant instruction tx hashes: %v", st.ID, err)
		}
	}
	instruction := merchantInstruction{
		Reference:     sess.ID.String(),
		FiatCurrency:  sess.FiatCurrency,
		CryptoAsset:   sess.CryptoAsset,
		CryptoNetwork: sess.CryptoNetwork,
		CryptoAmount:  cryptoAmount,
		TxHashes:      txs,
		Recipient:     dest,
		PayoutAmount:  payout,
		ProfitAmount:  profit,
		Estimated:     estimated,
		ProfitBank:    s.whatsappClient().cfg.ProfitAccountBank,
		ProfitNumber:  s.whatsappClient().cfg.ProfitAccountNumber,
		ProfitName:    s.whatsappClient().cfg.ProfitAccountName,
		Description:   sess.Description,
	}
	s.sendMerchantInstruction(ctx, st, instruction)
	return nil
}

// sendMerchantInstruction sends the WhatsApp template, then posts the ops
// copy (with the "Settlement completed" button) to Telegram — saying
// whether WhatsApp carried it. Neither failure moves the settlement: it
// stays awaiting_merchant_payment and visible in the ops queue.
func (s *Store) sendMerchantInstruction(ctx context.Context, st *Settlement, i merchantInstruction) {
	var phone string
	if err := s.pool.QueryRow(ctx, `SELECT whatsapp_phone FROM tenants WHERE id = $1`, st.TenantID).Scan(&phone); err != nil {
		log.Printf("settlement: %s load merchant whatsapp phone: %v", st.ID, err)
	}

	notDelivered := ""
	if phone == "" {
		notDelivered = "the merchant has no WhatsApp number configured"
	} else if messageID, err := s.whatsappClient().sendTemplate(ctx, phone, buildTemplateParameters(i)); err != nil {
		notDelivered = err.Error()
	} else {
		if _, err := s.pool.Exec(ctx, `UPDATE settlements SET merchant_whatsapp_message_id = $2 WHERE id = $1`, st.ID, messageID); err != nil {
			log.Printf("settlement: %s record whatsapp message id: %v", st.ID, err)
		}
		log.Printf("settlement: %s merchant instruction sent on whatsapp (%s)", st.ID, messageID)
	}
	if notDelivered != "" {
		log.Printf("settlement: %s merchant instruction NOT sent on whatsapp: %s", st.ID, notDelivered)
	}

	if s.telegram == nil {
		if notDelivered != "" {
			log.Printf("settlement: %s merchant instruction reached nobody (no Telegram configured)", st.ID)
		}
		return
	}
	text, keyboard := merchantTelegramMessage(st.ID.String(), i, phone, notDelivered)
	posted, err := s.telegram.broadcast(ctx, text, keyboard)
	if err != nil {
		log.Printf("settlement: %s merchant instruction telegram: %v", st.ID, err)
		return
	}
	s.recordTelegramMessages(ctx, st.ID.String(), posted)
	if _, err := s.pool.Exec(ctx, `UPDATE settlements SET ops_paged_at = now() WHERE id = $1`, st.ID); err != nil {
		log.Printf("settlement: %s mark ops paged: %v", st.ID, err)
	}
}

// whatsappClient is s.whatsapp, or an unconfigured client (every send fails
// with a reason) for a Store built without New.
func (s *Store) whatsappClient() *whatsappClient {
	if s.whatsapp == nil {
		return newWhatsAppClient(WhatsAppConfig{})
	}
	return s.whatsapp
}

// recordTelegramMessages remembers where an alert with a "Settlement
// completed" button landed, so the first press can clear it everywhere.
// Best-effort: a stale button is harmless (ManualSettle refuses it).
func (s *Store) recordTelegramMessages(ctx context.Context, settlementID string, posted []postedMessage) {
	for _, m := range posted {
		if _, err := s.pool.Exec(ctx,
			`INSERT INTO settlement_telegram_messages (settlement_id, chat_id, message_id) VALUES ($1, $2, $3)
			 ON CONFLICT DO NOTHING`,
			settlementID, m.ChatID, m.MessageID,
		); err != nil {
			log.Printf("settlement: %s record telegram message: %v", settlementID, err)
		}
	}
}
