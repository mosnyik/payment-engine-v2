package settlement

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
)

var bankFields = []string{"account_number", "bank_code", "account_name"}

// inquiryServer answers Hyparrow's account inquiry with status/body and
// counts the calls.
func inquiryServer(t *testing.T, status int, body string) (*Store, *int32) {
	t.Helper()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/money-transfer/account-inquiry" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return &Store{providers: map[string]SettlementProvider{HyparrowProviderName: newHyparrowProvider(testHyparrowConfig(srv.URL))}}, &calls
}

func TestVerifyPayoutDestination_ReturnsBankAccountName(t *testing.T) {
	s, _ := inquiryServer(t, http.StatusOK, `{"success":true,"data":{"accountName":"ADA OBI"}}`)
	name, err := s.VerifyPayoutDestination(context.Background(), "NGN", bankFields, ngnDestination)
	if err != nil || name != "ADA OBI" {
		t.Fatalf("expected ADA OBI, got %q (%v)", name, err)
	}
}

func TestVerifyPayoutDestination_RejectsAccountTheBankDoesNotKnow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"400", http.StatusBadRequest, `{"success":false,"error":"Invalid account"}`},
		{"404", http.StatusNotFound, `{"success":false,"error":"Account not found"}`},
		{"422", http.StatusUnprocessableEntity, `{"success":false,"error":"Unknown bank"}`},
		{"200 without name", http.StatusOK, `{"success":false,"message":"Account not found"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := inquiryServer(t, tc.status, tc.body)
			_, err := s.VerifyPayoutDestination(context.Background(), "NGN", bankFields, ngnDestination)
			if !errors.Is(err, corridor.ErrDestinationInvalid) {
				t.Fatalf("expected ErrDestinationInvalid, got %v", err)
			}
		})
	}
}

// Hyparrow being down, rate-limiting or rejecting our credentials says
// nothing about the account — the session must still be created.
func TestVerifyPayoutDestination_LookupOutageDoesNotBlock(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusTooManyRequests, http.StatusUnauthorized, http.StatusForbidden} {
		s, _ := inquiryServer(t, status, `{"error":"unavailable"}`)
		name, err := s.VerifyPayoutDestination(context.Background(), "NGN", bankFields, ngnDestination)
		if err != nil || name != "" {
			t.Fatalf("HTTP %d: expected no error and no name, got %q (%v)", status, name, err)
		}
	}

	// Unreachable host.
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	s := &Store{providers: map[string]SettlementProvider{HyparrowProviderName: newHyparrowProvider(testHyparrowConfig(srv.URL))}}
	if _, err := s.VerifyPayoutDestination(context.Background(), "NGN", bankFields, ngnDestination); err != nil {
		t.Fatalf("unreachable hyparrow: expected no error, got %v", err)
	}
}

func TestVerifyPayoutDestination_FormatChecksRunBeforeAnyLookup(t *testing.T) {
	s, calls := inquiryServer(t, http.StatusOK, `{"success":true,"data":{"accountName":"ADA OBI"}}`)
	for _, dest := range []string{
		`{"account_number":"12345","bank_code":"058","account_name":"A"}`,
		`{"account_number":"01234567AB","bank_code":"058","account_name":"A"}`,
		`{"account_number":"0123456789","bank_code":"GTB","account_name":"A"}`,
		`{"account_number":"0123456789","bank_code":"","account_name":"A"}`,
		`"not an object"`,
	} {
		if _, err := s.VerifyPayoutDestination(context.Background(), "NGN", bankFields, json.RawMessage(dest)); !errors.Is(err, corridor.ErrDestinationInvalid) {
			t.Errorf("%s: expected ErrDestinationInvalid, got %v", dest, err)
		}
	}
	if *calls != 0 {
		t.Fatalf("expected no bank lookup for malformed details, got %d", *calls)
	}
}

func TestVerifyPayoutDestination_OnlyNGNBankCorridors(t *testing.T) {
	s, calls := inquiryServer(t, http.StatusBadRequest, `{"success":false}`)
	ctx := context.Background()
	if _, err := s.VerifyPayoutDestination(ctx, "KES", bankFields, ngnDestination); err != nil {
		t.Fatalf("non-NGN corridor: %v", err)
	}
	if _, err := s.VerifyPayoutDestination(ctx, "NGN", []string{"wallet_address"}, json.RawMessage(`{"wallet_address":"x"}`)); err != nil {
		t.Fatalf("NGN corridor without bank fields: %v", err)
	}
	if *calls != 0 {
		t.Fatalf("expected no lookups, got %d", *calls)
	}

	// Hyparrow not configured: format checks still apply, no lookup.
	off := &Store{providers: map[string]SettlementProvider{HyparrowProviderName: newHyparrowProvider(HyparrowConfig{})}}
	if name, err := off.VerifyPayoutDestination(ctx, "NGN", bankFields, ngnDestination); err != nil || name != "" {
		t.Fatalf("hyparrow disabled: got %q (%v)", name, err)
	}
	if _, err := off.VerifyPayoutDestination(ctx, "NGN", bankFields, json.RawMessage(`{"account_number":"1","bank_code":"058"}`)); !errors.Is(err, corridor.ErrDestinationInvalid) {
		t.Fatalf("hyparrow disabled: expected the format check, got %v", err)
	}
}

func TestHyparrowNarration(t *testing.T) {
	id := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	if got := hyparrowNarration(id, ""); got != "2Settle payout 11111111" {
		t.Fatalf("no description: got %q", got)
	}
	if got := hyparrowNarration(id, "  rent \n for   June "); got != "2Settle payout 11111111 rent for June" {
		t.Fatalf("whitespace: got %q", got)
	}
	long := hyparrowNarration(id, strings.Repeat("é", 300))
	if n := utf8.RuneCountInString(long); n != hyparrowMaxNarration {
		t.Fatalf("expected the narration capped at %d characters, got %d", hyparrowMaxNarration, n)
	}
}

func TestHyparrowDispatch_NarrationCarriesDescription(t *testing.T) {
	f := &fakeHyparrow{sendStatus: http.StatusOK, sendBody: `{"success":true,"data":{"TransferCode":"TRF1","Status":"pending"}}`}
	p := newTestHyparrow(t, f)
	req := ngnPayout(ngnDestination)
	req.Description = "School fees"
	if _, err := p.Dispatch(context.Background(), req); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if len(f.sent) != 1 || f.sent[0].Narration != "2Settle payout 11111111 School fees" {
		t.Fatalf("unexpected narration: %+v", f.sent)
	}
}

func TestManualPayoutMessage_ShowsDescription(t *testing.T) {
	st := &Settlement{SessionID: uuid.New(), FiatCurrency: "NGN", TenantPayableAmount: decimal.NewFromInt(5000)}
	dest := bankDestination{AccountNumber: "0123456789", BankCode: "058", AccountName: "Ada Obi"}

	text, _ := manualPayoutMessage(st, dest, "invalid account", "Rent <June> & bills")
	if !strings.Contains(text, "<b>Description:</b> Rent &lt;June&gt; &amp; bills") {
		t.Fatalf("expected the escaped description in the alert:\n%s", text)
	}
	text, _ = manualPayoutMessage(st, dest, "invalid account", "")
	if strings.Contains(text, "Description:") {
		t.Fatalf("expected no description line when there is none:\n%s", text)
	}
}
