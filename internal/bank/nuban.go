package bank

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// NubanResolver uses Nuban's account-name lookup — the same API and key
// (NUBAN_API_KEY) as v1:
//
//	GET https://app.nuban.com.ng/api/<key>?bank_code=<code>&acc_no=<number>
//
// A hit is a JSON array of {account_number, account_name, bank_code,
// bank_name}; a miss is an object {"error": true, "message": "..."}.
//
// The key is part of the URL path, so no error from here ever carries the
// URL (net/http's *url.Error would print it).
type NubanResolver struct {
	baseURL string
	apiKey  string
	client  *http.Client
}

func NewNubanResolver(baseURL, apiKey string) *NubanResolver {
	return &NubanResolver{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		client:  &http.Client{Timeout: 10 * time.Second},
	}
}

type nubanAccount struct {
	AccountNumber string `json:"account_number"`
	AccountName   string `json:"account_name"`
	BankCode      string `json:"bank_code"`
	BankName      string `json:"bank_name"`
}

func (n *NubanResolver) Resolve(ctx context.Context, bankCode, accountNumber string) (Account, error) {
	q := url.Values{}
	q.Set("bank_code", bankCode)
	q.Set("acc_no", accountNumber)
	endpoint := n.baseURL + "/api/" + url.PathEscape(n.apiKey) + "?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Account{}, fmt.Errorf("%w: nuban: build request", ErrUnavailable)
	}
	req.Header.Set("Accept", "application/json")

	res, err := n.client.Do(req)
	if err != nil {
		return Account{}, fmt.Errorf("%w: nuban: request failed", ErrUnavailable)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return Account{}, fmt.Errorf("%w: nuban: could not read response", ErrUnavailable)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return Account{}, fmt.Errorf("%w: nuban: HTTP %d", ErrUnavailable, res.StatusCode)
	}

	var hits []nubanAccount
	if err := json.Unmarshal(raw, &hits); err == nil {
		if len(hits) == 0 || strings.TrimSpace(hits[0].AccountName) == "" {
			return Account{}, ErrAccountNotFound
		}
		h := hits[0]
		return Account{
			AccountNumber: h.AccountNumber,
			AccountName:   h.AccountName,
			BankCode:      h.BankCode,
			BankName:      h.BankName,
		}, nil
	}

	var miss struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if err := json.Unmarshal(raw, &miss); err != nil {
		return Account{}, fmt.Errorf("%w: nuban: unexpected response shape", ErrUnavailable)
	}
	if accountProblem(miss.Message) {
		return Account{}, fmt.Errorf("%w: nuban: %s", ErrUnavailable, truncate(miss.Message, 120))
	}
	return Account{}, ErrAccountNotFound
}

// accountProblem reports whether a Nuban error message is about our own
// account (key, balance, rate limit) rather than the bank account looked
// up — those must surface as unavailable, never as "not found".
func accountProblem(msg string) bool {
	m := strings.ToLower(msg)
	for _, s := range []string{"api key", "api_key", "apikey", "balance", "credit", "limit", "unauthori", "subscription", "expired"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
