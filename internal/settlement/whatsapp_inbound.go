package settlement

// Merchant replies to settlement instructions -> Telegram (v1 8d91d18).
//
// The instruction asks the merchant to share evidence of payment. Our
// WhatsApp number is on the Cloud API, so replies only exist as webhooks:
// Meta POSTs them to /v2/webhooks/whatsapp and each one (text, photo or
// PDF) is forwarded to every ops Telegram chat, with a "Settlement
// completed" button while the settlement is still waiting.
//
// Matching a reply to a settlement:
//  1. Quoted reply — context.id is the instruction's message id
//     (settlements.merchant_whatsapp_message_id). Exact.
//  2. Otherwise by sender: that merchant's settlements awaiting payment.
//     One -> that one; several -> forwarded with the list; none ->
//     forwarded as unmatched. Nothing is dropped.
//
// Meta retries non-2xx deliveries, so a failed forward returns an error
// (the route answers 500). Message ids already forwarded are recorded in
// whatsapp_inbound_messages and skipped on redelivery, across restarts.

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

var (
	// ErrWhatsAppDisabled: WHATSAPP_APP_SECRET isn't set, so inbound
	// webhooks can't be verified and are refused.
	ErrWhatsAppDisabled = errors.New("settlement: whatsapp webhook not configured")
	// ErrInvalidWhatsAppSignature: X-Hub-Signature-256 didn't match.
	ErrInvalidWhatsAppSignature = errors.New("settlement: invalid whatsapp webhook signature")
)

const (
	// Telegram caps captions at 1024 characters and messages at 4096.
	telegramCaptionLimit = 1024
	telegramMessageLimit = 4096
	// Telegram rejects photos above 10 MB; those go as documents.
	telegramPhotoLimit = 10 << 20
	// maxSenderMatches bounds the "several open settlements" list.
	maxSenderMatches = 10
)

type whatsappMedia struct {
	ID       string `json:"id"`
	Caption  string `json:"caption"`
	MimeType string `json:"mime_type"`
	Filename string `json:"filename"`
}

type whatsappInboundMessage struct {
	From    string `json:"from"`
	ID      string `json:"id"`
	Type    string `json:"type"`
	Context *struct {
		ID string `json:"id"`
	} `json:"context"`
	Text *struct {
		Body string `json:"body"`
	} `json:"text"`
	Image    *whatsappMedia `json:"image"`
	Document *whatsappMedia `json:"document"`
}

type whatsappWebhook struct {
	Object string `json:"object"`
	Entry  []struct {
		Changes []struct {
			Field string `json:"field"`
			Value struct {
				Metadata struct {
					PhoneNumberID string `json:"phone_number_id"`
				} `json:"metadata"`
				Contacts []struct {
					WaID    string `json:"wa_id"`
					Profile struct {
						Name string `json:"name"`
					} `json:"profile"`
				} `json:"contacts"`
				Messages []whatsappInboundMessage `json:"messages"`
			} `json:"value"`
		} `json:"changes"`
	} `json:"entry"`
}

// VerifyWhatsAppSubscription answers Meta's one-time callback check
// (GET ?hub.mode=subscribe&hub.verify_token=...&hub.challenge=...): the
// challenge to echo back, or ok false to refuse.
func (s *Store) VerifyWhatsAppSubscription(mode, token, challenge string) (string, bool) {
	want := s.whatsappClient().cfg.WebhookVerifyToken
	if want == "" || mode != "subscribe" || challenge == "" ||
		subtle.ConstantTimeCompare([]byte(token), []byte(want)) != 1 {
		return "", false
	}
	return challenge, true
}

// replySettlement is the slice of a settlement a forwarded reply shows.
type replySettlement struct {
	ID           uuid.UUID
	SessionID    uuid.UUID
	Status       Status
	FiatCurrency string
	Payout       decimal.Decimal
}

// replyMatch: exact (quoted reply) or by sender (zero or more).
type replyMatch struct {
	exact    *replySettlement
	bySender []replySettlement
}

func (m replyMatch) single() *replySettlement {
	if m.exact != nil {
		return m.exact
	}
	if len(m.bySender) == 1 {
		return &m.bySender[0]
	}
	return nil
}

// HandleWhatsAppWebhook verifies and processes one Meta delivery,
// forwarding every merchant message in it to Telegram. An error means at
// least one message wasn't forwarded and Meta should redeliver.
func (s *Store) HandleWhatsAppWebhook(ctx context.Context, signature string, body []byte) error {
	secret := s.whatsappClient().cfg.AppSecret
	if secret == "" {
		return ErrWhatsAppDisabled
	}
	if !verifyMetaSignature(body, signature, secret) {
		return ErrInvalidWhatsAppSignature
	}

	var payload whatsappWebhook
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("settlement: parse whatsapp webhook: %w", err)
	}
	if payload.Object != "whatsapp_business_account" {
		return nil
	}
	if s.telegram == nil {
		log.Printf("settlement: whatsapp reply received but Telegram alerts are disabled — not forwarded")
		return nil
	}

	var failures []string
	for _, entry := range payload.Entry {
		for _, change := range entry.Changes {
			if change.Field != "messages" || len(change.Value.Messages) == 0 {
				continue // delivery/read statuses etc.
			}
			// Only our own number (one app can be subscribed to several).
			if ours, got := s.whatsappClient().cfg.PhoneNumberID, change.Value.Metadata.PhoneNumberID; ours != "" && got != "" && got != ours {
				continue
			}
			names := map[string]string{}
			for _, c := range change.Value.Contacts {
				names[c.WaID] = c.Profile.Name
			}
			for _, msg := range change.Value.Messages {
				if err := s.forwardOnce(ctx, msg, names[msg.From]); err != nil {
					failures = append(failures, fmt.Sprintf("%s: %v", msg.ID, err))
				}
			}
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("settlement: failed to forward %d whatsapp message(s): %s", len(failures), strings.Join(failures, "; "))
	}
	return nil
}

// forwardOnce claims the message id, forwards it, and gives the claim back
// if forwarding failed so Meta's redelivery is tried again.
func (s *Store) forwardOnce(ctx context.Context, msg whatsappInboundMessage, merchantName string) error {
	if msg.ID == "" {
		return nil
	}
	tag, err := s.pool.Exec(ctx, `INSERT INTO whatsapp_inbound_messages (message_id) VALUES ($1) ON CONFLICT DO NOTHING`, msg.ID)
	if err != nil {
		return fmt.Errorf("record message: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil // already forwarded
	}
	if err := s.forwardReply(ctx, msg, merchantName); err != nil {
		if _, delErr := s.pool.Exec(ctx, `DELETE FROM whatsapp_inbound_messages WHERE message_id = $1`, msg.ID); delErr != nil {
			log.Printf("settlement: release whatsapp message %s: %v", msg.ID, delErr)
		}
		return err
	}
	return nil
}

func (s *Store) findReplySettlement(ctx context.Context, msg whatsappInboundMessage) (replyMatch, error) {
	const cols = `id, session_id, status, fiat_currency, tenant_payable_amount`
	scan := func(row pgx.Row) (replySettlement, error) {
		var r replySettlement
		var status string
		err := row.Scan(&r.ID, &r.SessionID, &status, &r.FiatCurrency, &r.Payout)
		r.Status = Status(status)
		return r, err
	}

	if msg.Context != nil && msg.Context.ID != "" {
		r, err := scan(s.pool.QueryRow(ctx,
			`SELECT `+cols+` FROM settlements WHERE merchant_whatsapp_message_id = $1`, msg.Context.ID))
		if err == nil {
			return replyMatch{exact: &r}, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return replyMatch{}, fmt.Errorf("match quoted reply: %w", err)
		}
	}

	sender := digitsOnly(msg.From)
	if sender == "" {
		return replyMatch{}, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT st.id, st.session_id, st.status, st.fiat_currency, st.tenant_payable_amount
		 FROM settlements st JOIN tenants t ON t.id = st.tenant_id
		 WHERE regexp_replace(t.whatsapp_phone, '[^0-9]', '', 'g') = $1
		   AND st.status = $2
		 ORDER BY st.created_at DESC LIMIT $3`,
		sender, string(StatusAwaitingMerchantPayment), maxSenderMatches,
	)
	if err != nil {
		return replyMatch{}, fmt.Errorf("match sender: %w", err)
	}
	defer rows.Close()
	var m replyMatch
	for rows.Next() {
		r, err := scan(rows)
		if err != nil {
			return replyMatch{}, fmt.Errorf("match sender: scan: %w", err)
		}
		m.bySender = append(m.bySender, r)
	}
	return m, rows.Err()
}

func replyHeader(m replyMatch, sender, merchantName string) string {
	merchant := "+" + esc(sender)
	if merchantName != "" {
		merchant = esc(merchantName) + " (+" + esc(sender) + ")"
	}
	lines := []string{"<b>Payment evidence from merchant</b>", "", "<b>Merchant:</b> " + merchant}
	switch r := m.single(); {
	case r != nil:
		lines = append(lines,
			"<b>Session:</b> <code>"+esc(r.SessionID.String())+"</code>",
			"<b>Customer payout:</b> "+esc(formatMoney(r.FiatCurrency, r.Payout)))
		if r.Status != StatusAwaitingMerchantPayment {
			lines = append(lines, "<b>Status:</b> already "+esc(string(r.Status)))
		}
	case len(m.bySender) > 1:
		ids := make([]string, len(m.bySender))
		for i, r := range m.bySender {
			ids[i] = "<code>" + esc(r.SessionID.String()) + "</code>"
		}
		lines = append(lines, fmt.Sprintf("<b>Session:</b> not matched — this merchant has %d settlements awaiting payment: %s", len(m.bySender), strings.Join(ids, ", ")))
	default:
		lines = append(lines, "<b>Session:</b> not matched — no settlement awaiting payment for this number")
	}
	return strings.Join(lines, "\n")
}

func replyKeyboard(m replyMatch) *telegramKeyboard {
	r := m.single()
	if r == nil || r.Status != StatusAwaitingMerchantPayment {
		return nil
	}
	return &telegramKeyboard{InlineKeyboard: [][]telegramButton{
		{{Text: "Settlement completed", CallbackData: telegramSettleAction + r.ID.String()}},
	}}
}

// withBody appends the merchant's text (escaped) to header, cut to limit
// characters.
func withBody(header, body string, limit int) string {
	text := header
	if b := strings.TrimSpace(body); b != "" {
		text = header + "\n\n" + esc(b)
	}
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	r := []rune(text)
	return string(r[:limit-1]) + "…"
}

var mimeExtension = map[string]string{
	"image/jpeg":      "jpg",
	"image/png":       "png",
	"image/webp":      "webp",
	"application/pdf": "pdf",
}

func (s *Store) forwardReply(ctx context.Context, msg whatsappInboundMessage, merchantName string) error {
	match, err := s.findReplySettlement(ctx, msg)
	if err != nil {
		return err
	}
	header := replyHeader(match, msg.From, merchantName)
	keyboard := replyKeyboard(match)
	reference := "unmatched"
	if r := match.single(); r != nil {
		reference = r.SessionID.String()
	}

	var media *whatsappMedia
	switch msg.Type {
	case "image":
		media = msg.Image
	case "document":
		media = msg.Document
	}

	var posted []postedMessage
	switch {
	case msg.Type == "text":
		body := ""
		if msg.Text != nil {
			body = msg.Text.Body
		}
		posted, err = s.telegram.broadcast(ctx, withBody(header, body, telegramMessageLimit), keyboard)
	case media != nil && media.ID != "":
		data, mimeType, dlErr := s.whatsappClient().downloadMedia(ctx, media.ID)
		if dlErr != nil {
			// Don't lose the evidence silently: tell ops it arrived.
			log.Printf("settlement: whatsapp %s %s download: %v", msg.Type, media.ID, dlErr)
			note := fmt.Sprintf("%s\n\n<i>The merchant sent a %s, but it could not be downloaded from WhatsApp: %s. Ask them to send it another way.</i>",
				header, esc(msg.Type), esc(dlErr.Error()))
			posted, err = s.telegram.broadcast(ctx, withBody(note, media.Caption, telegramMessageLimit), keyboard)
			break
		}
		if media.MimeType != "" {
			mimeType = media.MimeType
		}
		filename := media.Filename
		if filename == "" {
			ext := mimeExtension[strings.TrimSpace(strings.SplitN(mimeType, ";", 2)[0])]
			if ext == "" {
				ext = "bin"
			}
			filename = reference + "-evidence." + ext
		}
		kind := "document"
		if msg.Type == "image" && len(data) <= telegramPhotoLimit {
			kind = "photo"
		}
		posted, err = s.telegram.broadcastFile(ctx, kind, telegramFile{Data: data, Filename: filename, MimeType: mimeType},
			withBody(header, media.Caption, telegramCaptionLimit), keyboard)
	default:
		posted, err = s.telegram.broadcast(ctx,
			fmt.Sprintf("%s\n\n<i>The merchant sent a %s message, which can't be forwarded. Ask them for a screenshot, PDF or text instead.</i>", header, esc(msg.Type)),
			keyboard)
	}
	if err != nil {
		return fmt.Errorf("telegram delivery failed: %w", err)
	}
	if keyboard != nil {
		s.recordTelegramMessages(ctx, match.single().ID.String(), posted)
	}
	log.Printf("settlement: forwarded merchant whatsapp %s %s (%s) to telegram", msg.Type, msg.ID, reference)
	return nil
}
