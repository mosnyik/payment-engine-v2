package settlement

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

// TelegramConfig configures the ops Telegram group settlement falls back to
// when automatic payout fails (ARCHITECTURE.md §8 "Manual payout fallback").
// WebhookSecret is the secret_token registered with Telegram's setWebhook;
// without it the "Settlement completed" button can't be accepted, so alerts
// still go out but manual settles are refused.
type TelegramConfig struct {
	Enabled  bool
	BotToken string
	// ChatID is one or more ops chat IDs, comma-separated. Every alert goes
	// to each; a button press is accepted from any of them.
	ChatID        string
	WebhookSecret string
	// APIURL defaults to https://api.telegram.org — overridable for tests.
	APIURL string
}

const (
	telegramDefaultAPIURL = "https://api.telegram.org"
	telegramTimeout       = 10 * time.Second
	// telegramSettleAction prefixes the manual-settle button's callback_data
	// (Telegram caps callback_data at 64 bytes; "settle:" + a UUID is 43).
	telegramSettleAction = "settle:"
	// Bot API caps copy_text at 256 characters.
	telegramCopyTextMax = 256
)

type telegramNotifier struct {
	cfg     TelegramConfig
	chatIDs []string
	client  *http.Client
}

// newTelegramNotifier returns nil unless alerts are enabled and have a bot
// and at least one chat to post to — every caller treats nil as "no
// Telegram fallback", so the pipeline behaves exactly as it did without it.
func newTelegramNotifier(cfg TelegramConfig) *telegramNotifier {
	chatIDs := parseChatIDs(cfg.ChatID)
	if !cfg.Enabled || cfg.BotToken == "" || len(chatIDs) == 0 {
		return nil
	}
	if cfg.APIURL == "" {
		cfg.APIURL = telegramDefaultAPIURL
	}
	cfg.APIURL = strings.TrimRight(cfg.APIURL, "/")
	return &telegramNotifier{cfg: cfg, chatIDs: chatIDs, client: &http.Client{Timeout: telegramTimeout}}
}

// parseChatIDs splits a comma-separated TELEGRAM_CHAT_ID, trimming spaces
// and dropping blanks and duplicates, in order.
func parseChatIDs(raw string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, id := range strings.Split(raw, ",") {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// isAllowedChat reports whether chatID is one of the configured ops chats.
func (t *telegramNotifier) isAllowedChat(chatID int64) bool {
	id := strconv.FormatInt(chatID, 10)
	for _, c := range t.chatIDs {
		if c == id {
			return true
		}
	}
	return false
}

type telegramButton struct {
	Text         string            `json:"text"`
	CallbackData string            `json:"callback_data,omitempty"`
	CopyText     *telegramCopyText `json:"copy_text,omitempty"`
}

// telegramCopyText makes a button copy its text on tap (Bot API 7.11+).
type telegramCopyText struct {
	Text string `json:"text"`
}

type telegramKeyboard struct {
	InlineKeyboard [][]telegramButton `json:"inline_keyboard"`
}

func copyButton(label, value string) telegramButton {
	if len(value) > telegramCopyTextMax {
		value = value[:telegramCopyTextMax]
	}
	return telegramButton{Text: label, CopyText: &telegramCopyText{Text: value}}
}

func (t *telegramNotifier) call(ctx context.Context, method string, payload any) error {
	_, err := t.callResult(ctx, method, payload)
	return err
}

// callResult is call returning the response body (Telegram's
// {"ok":true,"result":...} envelope).
func (t *telegramNotifier) callResult(ctx context.Context, method string, payload any) ([]byte, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.cfg.APIURL+"/bot"+t.cfg.BotToken+"/"+method, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		// The URL embeds the bot token — never let it reach a log line.
		return nil, fmt.Errorf("telegram %s: request failed", method)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if len(body) > 512 {
			body = body[:512]
		}
		return nil, fmt.Errorf("telegram %s: HTTP %d: %s", method, resp.StatusCode, body)
	}
	return body, nil
}

// postedMessage is one alert as delivered to one chat — what clearing its
// buttons later needs.
type postedMessage struct {
	ChatID    int64
	MessageID int64
}

// broadcast posts text to every configured chat. It succeeds if at least
// one chat received it — a payout alert that reached ops somewhere must
// not be treated as undelivered (that would fail the settlement while a
// live "Settlement completed" button exists). Each failed chat is logged.
// posted lists the deliveries whose message id Telegram reported.
func (t *telegramNotifier) broadcast(ctx context.Context, text string, keyboard *telegramKeyboard) (posted []postedMessage, err error) {
	var errs []error
	delivered := 0
	for _, chatID := range t.chatIDs {
		payload := map[string]any{"chat_id": chatID, "text": text, "parse_mode": "HTML"}
		if keyboard != nil {
			payload["reply_markup"] = keyboard
		}
		body, err := t.callResult(ctx, "sendMessage", payload)
		if err != nil {
			log.Printf("settlement: telegram send to chat %s: %v", chatID, err)
			errs = append(errs, fmt.Errorf("chat %s: %w", chatID, err))
			continue
		}
		delivered++
		if m, ok := postedFrom(body, chatID); ok {
			posted = append(posted, m)
		}
	}
	if delivered == 0 {
		return nil, errors.Join(errs...)
	}
	return posted, nil
}

// telegramFile is a photo or document to post (forwarded merchant
// evidence).
type telegramFile struct {
	Data     []byte
	Filename string
	MimeType string
}

// broadcastFile posts a photo (kind "photo") or document (kind "document")
// with an HTML caption to every configured chat — same "succeeds if any
// chat received it" rule as broadcast.
func (t *telegramNotifier) broadcastFile(ctx context.Context, kind string, file telegramFile, caption string, keyboard *telegramKeyboard) ([]postedMessage, error) {
	method := "sendDocument"
	if kind == "photo" {
		method = "sendPhoto"
	}
	var errs []error
	var posted []postedMessage
	delivered := 0
	for _, chatID := range t.chatIDs {
		var buf bytes.Buffer
		form := multipart.NewWriter(&buf)
		_ = form.WriteField("chat_id", chatID)
		_ = form.WriteField("caption", caption)
		_ = form.WriteField("parse_mode", "HTML")
		if keyboard != nil {
			markup, _ := json.Marshal(keyboard)
			_ = form.WriteField("reply_markup", string(markup))
		}
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, kind, file.Filename))
		header.Set("Content-Type", file.MimeType)
		part, err := form.CreatePart(header)
		if err == nil {
			_, err = part.Write(file.Data)
		}
		if err == nil {
			err = form.Close()
		}
		if err != nil {
			return nil, fmt.Errorf("telegram %s: build form: %w", method, err)
		}

		body, err := t.postForm(ctx, method, form.FormDataContentType(), buf.Bytes())
		if err != nil {
			log.Printf("settlement: telegram %s to chat %s: %v", method, chatID, err)
			errs = append(errs, fmt.Errorf("chat %s: %w", chatID, err))
			continue
		}
		delivered++
		if m, ok := postedFrom(body, chatID); ok {
			posted = append(posted, m)
		}
	}
	if delivered == 0 {
		return nil, errors.Join(errs...)
	}
	return posted, nil
}

func (t *telegramNotifier) postForm(ctx context.Context, method, contentType string, payload []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.cfg.APIURL+"/bot"+t.cfg.BotToken+"/"+method, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	client := &http.Client{Timeout: 60 * time.Second} // uploads take longer than plain messages
	resp, err := client.Do(req)
	if err != nil {
		// The URL embeds the bot token — never let it reach a log line.
		return nil, fmt.Errorf("telegram %s: request failed", method)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if len(body) > 512 {
			body = body[:512]
		}
		return nil, fmt.Errorf("telegram %s: HTTP %d: %s", method, resp.StatusCode, body)
	}
	return body, nil
}

// postedFrom reads the message id out of a send* response.
func postedFrom(body []byte, chatID string) (postedMessage, bool) {
	var resp struct {
		Result struct {
			MessageID int64 `json:"message_id"`
			Chat      struct {
				ID int64 `json:"id"`
			} `json:"chat"`
		} `json:"result"`
	}
	if json.Unmarshal(body, &resp) != nil || resp.Result.MessageID == 0 {
		return postedMessage{}, false
	}
	chat := resp.Result.Chat.ID
	if chat == 0 {
		chat, _ = strconv.ParseInt(chatID, 10, 64)
	}
	return postedMessage{ChatID: chat, MessageID: resp.Result.MessageID}, true
}

func (t *telegramNotifier) sendMessage(ctx context.Context, text string, keyboard *telegramKeyboard) error {
	_, err := t.broadcast(ctx, text, keyboard)
	return err
}

func (t *telegramNotifier) answerCallback(ctx context.Context, callbackID, text string, showAlert bool) error {
	return t.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": callbackID, "text": text, "show_alert": showAlert})
}

// clearButtons removes the inline keyboard from an alert once it's handled,
// so the same button can't be pressed again from that message.
func (t *telegramNotifier) clearButtons(ctx context.Context, chatID, messageID int64) error {
	return t.call(ctx, "editMessageReplyMarkup", map[string]any{"chat_id": chatID, "message_id": messageID})
}

func esc(s string) string { return html.EscapeString(s) }

// payoutAmount is the raw two-decimal amount (no thousands separators) so it
// pastes cleanly into a banking app.
func payoutAmount(st *Settlement) string { return st.TenantPayableAmount.StringFixed(2) }

func manualPayoutMessage(st *Settlement, dest bankDestination, reason, description string) (string, *telegramKeyboard) {
	bank := dest.BankName
	if bank == "" {
		bank = dest.BankCode
	}
	purpose := ""
	if description != "" {
		purpose = "\n<b>Description:</b> " + esc(description)
	}
	text := fmt.Sprintf(`<b>Manual Settlement Required</b>

<b>Session:</b> <code>%s</code>
<b>Amount (%s):</b> <code>%s</code>
<b>Account:</b> <code>%s</code>
<b>Bank:</b> <code>%s</code>
<b>Name:</b> %s%s

<b>Error:</b> %s

Use the Copy buttons below, then mark the settlement completed after manual payment.`,
		esc(st.SessionID.String()), esc(st.FiatCurrency), esc(payoutAmount(st)),
		esc(dest.AccountNumber), esc(bank), esc(dest.AccountName), purpose, esc(reason))

	keyboard := &telegramKeyboard{InlineKeyboard: [][]telegramButton{
		{copyButton("Copy amount", payoutAmount(st)), copyButton("Copy account", dest.AccountNumber)},
		{copyButton("Copy bank", bank)},
		{{Text: "Settlement completed", CallbackData: telegramSettleAction + st.ID.String()}},
	}}
	return text, keyboard
}

// reviewMessage deliberately carries no manual-settle button: the transfer
// may still land, and paying by hand meanwhile would pay twice.
func reviewMessage(st *Settlement, reference, reason string) string {
	return fmt.Sprintf(`<b>Settlement Needs Review</b>

<b>Session:</b> <code>%s</code>
<b>Amount:</b> %s %s
<b>Reference:</b> <code>%s</code>

<b>Status:</b> %s

<b>Do NOT pay manually yet.</b> The transfer may still land. Look up the reference in the provider dashboard first.`,
		esc(st.SessionID.String()), esc(st.FiatCurrency), esc(payoutAmount(st)), esc(reference), esc(reason))
}

func reversalMessage(st *Settlement, reason string) string {
	return fmt.Sprintf(`<b>Settlement Reversed</b>

<b>Session:</b> <code>%s</code>
<b>Amount:</b> %s %s

<b>Reason:</b> %s

<b>Action Required:</b> Investigate and resolve via the settlement reversals queue.`,
		esc(st.SessionID.String()), esc(st.FiatCurrency), esc(payoutAmount(st)), esc(reason))
}

func manualSettledMessage(st *Settlement, by string) string {
	return fmt.Sprintf("<b>Manual settlement completed</b>\n\n<b>Session:</b> <code>%s</code>\n<b>Marked by:</b> %s",
		esc(st.SessionID.String()), esc(by))
}

// alertReview and alertReversal are best-effort pages: a Telegram outage
// must never fail the settlement transition that triggered them (ops_paged_at
// and the ops queue still surface the row).
func (s *Store) alertReview(ctx context.Context, st *Settlement, reference, reason string) {
	if s.telegram == nil {
		return
	}
	if err := s.telegram.sendMessage(ctx, reviewMessage(st, reference, reason), nil); err != nil {
		log.Printf("settlement: telegram review alert for %s: %v", st.ID, err)
	}
}

func (s *Store) alertReversal(ctx context.Context, st *Settlement, reason string) {
	if s.telegram == nil {
		return
	}
	if err := s.telegram.sendMessage(ctx, reversalMessage(st, reason), nil); err != nil {
		log.Printf("settlement: telegram reversal alert for %s: %v", st.ID, err)
	}
}
