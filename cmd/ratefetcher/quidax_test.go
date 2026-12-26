package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/rate"
)

func quidaxServer(t *testing.T, status int, body string) (*httptest.Server, *string) {
	t.Helper()
	var gotPath string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)
	return s, &gotPath
}

func TestQuidax_UsesBuyPrice(t *testing.T) {
	s, gotPath := quidaxServer(t, http.StatusOK,
		`{"status":"success","data":{"usdtngn":{"ticker":{"high":"1560","buy":1540.10,"sell":1551.25,"last":1545.0000000000000000},"at":1}}}`)

	got, err := newQuidaxClient(s.URL+"/api/v1/").FetchUSDFiatRate(context.Background(), "NGN")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !got.Equal(decimal.RequireFromString("1540.10")) {
		t.Fatalf("expected buy price 1540.10, got %s", got)
	}
	if *gotPath != "/api/v1/markets/tickers/usdtngn" {
		t.Fatalf("unexpected path %q", *gotPath)
	}
}

func TestQuidax_Rejects(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
	}{
		"non-200":        {http.StatusServiceUnavailable, `bad gateway`},
		"status not ok":  {http.StatusOK, `{"status":"error","message":"market not found"}`},
		"missing buy":    {http.StatusOK, `{"status":"success","data":{"usdtngn":{"ticker":{"sell":1540}}}}`},
		"zero buy":       {http.StatusOK, `{"status":"success","data":{"usdtngn":{"ticker":{"buy":0.0}}}}`},
		"unknown market": {http.StatusOK, `{"status":"success","data":{}}`},
		"malformed json": {http.StatusOK, `<html>`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s, _ := quidaxServer(t, tc.status, tc.body)
			if _, err := newQuidaxClient(s.URL).FetchUSDFiatRate(context.Background(), "NGN"); err == nil {
				t.Fatal("expected an error, got nil")
			}
		})
	}
}

// --- fetcher fallback behaviour ---

type fakeSource struct {
	rate  decimal.Decimal
	err   error
	calls int
}

func (f *fakeSource) FetchUSDFiatRate(context.Context, string) (decimal.Decimal, error) {
	f.calls++
	return f.rate, f.err
}

type fakeStore struct {
	upserts []rate.Quote
	deletes []string
}

func (s *fakeStore) Upsert(_ context.Context, q rate.Quote, _ string) error {
	s.upserts = append(s.upserts, q)
	return nil
}

func (s *fakeStore) Delete(_ context.Context, provider, _ string) error {
	s.deletes = append(s.deletes, provider)
	return nil
}

type fakeSender struct {
	mu   sync.Mutex
	sent []string // subject + "\n" + body
	err  error
	ch   chan struct{}
}

func newFakeSender() *fakeSender { return &fakeSender{ch: make(chan struct{}, 10)} }

func (s *fakeSender) Send(_ context.Context, to, subject, body string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() { s.ch <- struct{}{} }()
	if s.err != nil {
		return s.err
	}
	s.sent = append(s.sent, to+"\n"+subject+"\n"+body)
	return nil
}

func (s *fakeSender) waitSend(t *testing.T) {
	t.Helper()
	select {
	case <-s.ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for an email send")
	}
}

func (s *fakeSender) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.sent...)
}

func TestFetchOnce_QuidaxSuccess_StoresQuidaxAndClearsFallback(t *testing.T) {
	primary := &fakeSource{rate: decimal.NewFromInt(1550)}
	fallback := &fakeSource{rate: decimal.NewFromInt(1500)}
	store := &fakeStore{}
	sender := newFakeSender()
	f := &fetcher{primary: primary, fallback: fallback, store: store,
		alerts: newFailureAlerter(sender, staticRecipients("ops@test"), time.Minute, "test"), fiatCurrency: "NGN"}

	f.fetchOnce(context.Background())

	if fallback.calls != 0 {
		t.Fatalf("fallback should not be called when quidax succeeds")
	}
	if len(store.upserts) != 1 || store.upserts[0].Provider != rate.ProviderQuidax || !store.upserts[0].Rate.Equal(decimal.NewFromInt(1550)) {
		t.Fatalf("expected one quidax upsert of 1550, got %+v", store.upserts)
	}
	if len(store.deletes) != 1 || store.deletes[0] != rate.ProviderCoinMarketCap {
		t.Fatalf("expected the coinmarketcap fallback row to be cleared, got %v", store.deletes)
	}
	if len(sender.snapshot()) != 0 {
		t.Fatal("no alert expected on success")
	}
}

func TestFetchOnce_QuidaxFails_FallsBackAndEmails(t *testing.T) {
	primary := &fakeSource{err: errors.New("quidax usdtngn returned HTTP 503: down")}
	fallback := &fakeSource{rate: decimal.NewFromInt(1500)}
	store := &fakeStore{}
	sender := newFakeSender()
	f := &fetcher{primary: primary, fallback: fallback, store: store,
		alerts: newFailureAlerter(sender, staticRecipients("ops@test"), time.Minute, "test"), fiatCurrency: "NGN"}

	f.fetchOnce(context.Background())

	if len(store.upserts) != 1 || store.upserts[0].Provider != rate.ProviderCoinMarketCap {
		t.Fatalf("expected one coinmarketcap upsert, got %+v", store.upserts)
	}
	if len(store.deletes) != 0 {
		t.Fatalf("nothing should be deleted on fallback, got %v", store.deletes)
	}

	sender.waitSend(t) // first failure after a quiet period goes out immediately
	sent := sender.snapshot()
	if len(sent) != 1 {
		t.Fatalf("expected 1 email, got %d", len(sent))
	}
	for _, want := range []string{"ops@test", "Quidax rate API failed 1x (usdtngn)", "HTTP 503", "CoinMarketCap succeeded (1500)"} {
		if !strings.Contains(sent[0], want) {
			t.Errorf("email missing %q:\n%s", want, sent[0])
		}
	}
}

func TestFetchOnce_BothFail_ReportsRateNotUpdated(t *testing.T) {
	f := &fetcher{
		primary:      &fakeSource{err: errors.New("timeout")},
		fallback:     &fakeSource{err: errors.New("cmc 429")},
		store:        &fakeStore{},
		fiatCurrency: "NGN",
	}
	sender := newFakeSender()
	f.alerts = newFailureAlerter(sender, staticRecipients("ops@test"), time.Minute, "test")

	f.fetchOnce(context.Background())

	if n := len(f.store.(*fakeStore).upserts); n != 0 {
		t.Fatalf("expected no upserts, got %d", n)
	}
	sender.waitSend(t)
	if body := sender.snapshot()[0]; !strings.Contains(body, "CoinMarketCap failed too: cmc 429") || !strings.Contains(body, "rate NOT updated") {
		t.Fatalf("unexpected email body:\n%s", body)
	}
}

// --- digest batching ---

func TestAlerter_BatchesWithinWindow(t *testing.T) {
	sender := newFakeSender()
	a := newFailureAlerter(sender, staticRecipients("ops@test"), 150*time.Millisecond, "test")

	a.Record(quidaxFailure{Market: "usdtngn", Reason: "first", Fallback: "x"})
	sender.waitSend(t) // immediate

	a.Record(quidaxFailure{Market: "usdtngn", Reason: "second", Fallback: "x"})
	a.Record(quidaxFailure{Market: "usdtngn", Reason: "third", Fallback: "x"})
	if n := len(sender.snapshot()); n != 1 {
		t.Fatalf("later failures should wait for the window, got %d sends", n)
	}

	sender.waitSend(t) // after the window
	sent := sender.snapshot()
	if len(sent) != 2 || !strings.Contains(sent[1], "failed 2x") || !strings.Contains(sent[1], "second") || !strings.Contains(sent[1], "third") {
		t.Fatalf("expected one digest with both later failures, got %v", sent)
	}
}

func TestAlerter_SendFailureRequeues(t *testing.T) {
	sender := newFakeSender()
	sender.err = errors.New("resend down")
	a := newFailureAlerter(sender, staticRecipients("ops@test"), time.Hour, "test")

	a.Record(quidaxFailure{Market: "usdtngn", Reason: "boom", Fallback: "x"})
	sender.waitSend(t) // attempt fails

	sender.mu.Lock()
	sender.err = nil
	sender.mu.Unlock()
	a.Flush(context.Background()) // shutdown flush retries what's still buffered

	sent := sender.snapshot()
	if len(sent) != 1 || !strings.Contains(sent[0], "boom") {
		t.Fatalf("expected the failed digest to be retried on Flush, got %v", sent)
	}
}

func TestAlerter_DisabledWithoutSender(t *testing.T) {
	a := newFailureAlerter(nil, staticRecipients("ops@test"), time.Minute, "test")
	a.Record(quidaxFailure{Market: "usdtngn", Reason: "boom"})
	a.Flush(context.Background()) // must not panic
}

func TestAlerter_RecipientsResolvedAtSendTime(t *testing.T) {
	sender := newFakeSender()
	var mu sync.Mutex
	current := []string{"first@test"}
	recipients := func(context.Context) ([]string, error) {
		mu.Lock()
		defer mu.Unlock()
		return current, nil
	}
	a := newFailureAlerter(sender, recipients, time.Hour, "test")

	a.Record(quidaxFailure{Market: "usdtngn", Reason: "one"})
	sender.waitSend(t)

	mu.Lock()
	current = []string{"second@test", "third@test"} // admin changed alert_emails
	mu.Unlock()
	a.Record(quidaxFailure{Market: "usdtngn", Reason: "two"})
	a.Flush(context.Background())

	sent := sender.snapshot()
	if len(sent) != 3 || !strings.HasPrefix(sent[0], "first@test") ||
		!strings.HasPrefix(sent[1], "second@test") || !strings.HasPrefix(sent[2], "third@test") {
		t.Fatalf("expected the new list to be used for the second digest, got %v", sent)
	}
}

func TestAlerter_NoRecipientsDropsWithoutRetry(t *testing.T) {
	sender := newFakeSender()
	a := newFailureAlerter(sender, staticRecipients(), time.Hour, "test")
	a.Record(quidaxFailure{Market: "usdtngn", Reason: "boom"})
	a.Flush(context.Background())
	if n := len(sender.snapshot()); n != 0 {
		t.Fatalf("expected no sends without recipients, got %d", n)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.buffer) != 0 {
		t.Fatalf("expected nothing re-queued, got %d", len(a.buffer))
	}
}
