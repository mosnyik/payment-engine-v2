package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

const quidaxRequestTimeout = 8 * time.Second

// quidaxClient reads Quidax's public market ticker (no auth):
//
//	GET {apiURL}/markets/tickers/{market}   e.g. usdtngn
//	-> {"status":"success","data":{"usdtngn":{"at":1,"ticker":{"buy":1.0,"sell":1.0,"last":1.0}}}}
//
// An unknown market answers "success" with an empty data object.
//
// The rate is the ticker's `buy` field (best bid: what we get when
// selling USDT) — same as v1's rate/quidax.ts.
type quidaxClient struct {
	apiURL string
	client *http.Client
}

func newQuidaxClient(apiURL string) *quidaxClient {
	return &quidaxClient{
		apiURL: strings.TrimRight(apiURL, "/"),
		client: &http.Client{Timeout: quidaxRequestTimeout},
	}
}

// FetchUSDFiatRate returns the Quidax usdt<fiat> buy price — USDT treated
// as pegged 1:1 to USD, same convention coinmarketcap.go and
// internal/rate/assetprice.go already use.
func (c *quidaxClient) FetchUSDFiatRate(ctx context.Context, fiatCurrency string) (decimal.Decimal, error) {
	market := "usdt" + strings.ToLower(fiatCurrency)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiURL+"/markets/tickers/"+market, nil)
	if err != nil {
		return decimal.Decimal{}, fmt.Errorf("build quidax request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return decimal.Decimal{}, fmt.Errorf("call quidax %s: %w", market, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return decimal.Decimal{}, fmt.Errorf("read quidax %s response: %w", market, err)
	}
	if resp.StatusCode != http.StatusOK {
		return decimal.Decimal{}, fmt.Errorf("quidax %s returned HTTP %d: %s", market, resp.StatusCode, truncate(body, 300))
	}

	var parsed struct {
		Status string `json:"status"`
		Data   map[string]struct {
			Ticker struct {
				Buy *decimal.Decimal `json:"buy"`
			} `json:"ticker"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return decimal.Decimal{}, fmt.Errorf("parse quidax %s response: %w: %s", market, err, truncate(body, 300))
	}
	if parsed.Status != "success" {
		return decimal.Decimal{}, fmt.Errorf("quidax %s ticker returned status %q: %s", market, parsed.Status, truncate(body, 300))
	}
	ticker := parsed.Data[market].Ticker
	if ticker.Buy == nil {
		return decimal.Decimal{}, fmt.Errorf("quidax %s response missing data.%s.ticker.buy: %s", market, market, truncate(body, 300))
	}
	buy := *ticker.Buy
	if buy.LessThanOrEqual(decimal.Zero) {
		return decimal.Decimal{}, fmt.Errorf("quidax %s returned an invalid buy price: %s", market, buy)
	}
	return buy, nil
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "…"
}
