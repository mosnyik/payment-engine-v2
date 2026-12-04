package settlement

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// WhatsAppConfig is Meta's WhatsApp Cloud API, used for merchant-collection
// settlement: the instruction template out (merchant.go) and the
// merchant's replies in (whatsapp_inbound.go). Env names match v1's.
type WhatsAppConfig struct {
	// SettlementEnabled (WHATSAPP_SETTLEMENT_ENABLED) turns on sending the
	// settlement instruction. Off, the instruction goes to Telegram for ops
	// to forward by hand.
	SettlementEnabled bool
	PhoneNumberID     string
	AccessToken       string
	GraphVersion      string // default v21.0
	BaseURL           string // default https://graph.facebook.com
	// TemplateName/TemplateLang name the approved Utility template with the
	// 12 body parameters buildTemplateParameters fills.
	TemplateName string
	TemplateLang string
	// AppSecret signs inbound webhooks (X-Hub-Signature-256);
	// WebhookVerifyToken answers Meta's one-time callback check.
	AppSecret          string
	WebhookVerifyToken string
	// ProfitAccount is where the merchant pays 2Settle's spread.
	ProfitAccountBank   string
	ProfitAccountNumber string
	ProfitAccountName   string
}

const (
	whatsappDefaultBaseURL      = "https://graph.facebook.com"
	whatsappDefaultGraphVersion = "v21.0"
	whatsappTimeout             = 15 * time.Second
	// whatsappMaxMedia is Telegram's sendDocument limit — anything larger
	// couldn't be forwarded anyway.
	whatsappMaxMedia = 50 << 20
)

type whatsappClient struct {
	cfg    WhatsAppConfig
	client *http.Client
}

func newWhatsAppClient(cfg WhatsAppConfig) *whatsappClient {
	if cfg.BaseURL == "" {
		cfg.BaseURL = whatsappDefaultBaseURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.GraphVersion == "" {
		cfg.GraphVersion = whatsappDefaultGraphVersion
	}
	if cfg.TemplateLang == "" {
		cfg.TemplateLang = "en"
	}
	return &whatsappClient{cfg: cfg, client: &http.Client{Timeout: whatsappTimeout}}
}

// unavailableReason says why the settlement instruction can't be sent right
// now, or "" if it can be attempted.
func (c *whatsappClient) unavailableReason() string {
	switch {
	case !c.cfg.SettlementEnabled:
		return "WHATSAPP_SETTLEMENT_ENABLED is not true"
	case c.cfg.PhoneNumberID == "" || c.cfg.AccessToken == "":
		return "WHATSAPP_PHONE_NUMBER_ID / WHATSAPP_ACCESS_TOKEN not configured"
	case c.cfg.TemplateName == "":
		return "WHATSAPP_SETTLEMENT_TEMPLATE_NAME not configured"
	case c.cfg.ProfitAccountBank == "" || c.cfg.ProfitAccountNumber == "" || c.cfg.ProfitAccountName == "":
		return "PROFIT_ACCOUNT_BANK / PROFIT_ACCOUNT_NUMBER / PROFIT_ACCOUNT_NAME not configured"
	}
	return ""
}

func (c *whatsappClient) do(ctx context.Context, method, url string, body any) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.AccessToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("whatsapp: request failed: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, whatsappMaxMedia+1))
	if err != nil {
		return nil, fmt.Errorf("whatsapp: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, graphError(resp.StatusCode, data)
	}
	return data, nil
}

// graphError turns a Graph API error body into a readable error.
func graphError(status int, body []byte) error {
	var e struct {
		Error struct {
			Message   string `json:"message"`
			Code      int    `json:"code"`
			ErrorData struct {
				Details string `json:"details"`
			} `json:"error_data"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && (e.Error.Message != "" || e.Error.Code != 0) {
		detail := e.Error.ErrorData.Details
		if detail == "" {
			detail = e.Error.Message
		}
		return fmt.Errorf("whatsapp: HTTP %d: %d %s", status, e.Error.Code, detail)
	}
	if len(body) > 300 {
		body = body[:300]
	}
	return fmt.Errorf("whatsapp: HTTP %d: %s", status, body)
}

// sendTemplate sends the settlement template to phone (country code, any
// formatting) and returns Meta's message id.
func (c *whatsappClient) sendTemplate(ctx context.Context, phone string, params []string) (string, error) {
	if reason := c.unavailableReason(); reason != "" {
		return "", errors.New(reason)
	}
	parameters := make([]map[string]string, len(params))
	for i, p := range params {
		parameters[i] = map[string]string{"type": "text", "text": p}
	}
	body := map[string]any{
		"messaging_product": "whatsapp",
		"recipient_type":    "individual",
		"to":                digitsOnly(phone),
		"type":              "template",
		"template": map[string]any{
			"name":       c.cfg.TemplateName,
			"language":   map[string]string{"code": c.cfg.TemplateLang},
			"components": []any{map[string]any{"type": "body", "parameters": parameters}},
		},
	}
	data, err := c.do(ctx, http.MethodPost, fmt.Sprintf("%s/%s/%s/messages", c.cfg.BaseURL, c.cfg.GraphVersion, c.cfg.PhoneNumberID), body)
	if err != nil {
		return "", err
	}
	var resp struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(data, &resp); err != nil || len(resp.Messages) == 0 || resp.Messages[0].ID == "" {
		return "", errors.New("whatsapp: no message id in response")
	}
	return resp.Messages[0].ID, nil
}

// downloadMedia fetches an inbound image/document: the media id resolves
// to a short-lived URL that needs the same token.
func (c *whatsappClient) downloadMedia(ctx context.Context, mediaID string) (data []byte, mimeType string, err error) {
	meta, err := c.do(ctx, http.MethodGet, fmt.Sprintf("%s/%s/%s", c.cfg.BaseURL, c.cfg.GraphVersion, mediaID), nil)
	if err != nil {
		return nil, "", err
	}
	var m struct {
		URL      string `json:"url"`
		MimeType string `json:"mime_type"`
	}
	if err := json.Unmarshal(meta, &m); err != nil || m.URL == "" {
		return nil, "", fmt.Errorf("whatsapp: media %s has no download URL", mediaID)
	}
	data, err = c.do(ctx, http.MethodGet, m.URL, nil)
	if err != nil {
		return nil, "", err
	}
	if len(data) > whatsappMaxMedia {
		return nil, "", fmt.Errorf("whatsapp: media %s is larger than 50 MB", mediaID)
	}
	if m.MimeType == "" {
		m.MimeType = "application/octet-stream"
	}
	return data, m.MimeType, nil
}

// verifyMetaSignature checks X-Hub-Signature-256: "sha256=" +
// HMAC-SHA256(app secret, exact raw body).
func verifyMetaSignature(body []byte, header, appSecret string) bool {
	if appSecret == "" || header == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(appSecret))
	mac.Write(body)
	expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(header), []byte(expected))
}

func digitsOnly(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
}
