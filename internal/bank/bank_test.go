package bank

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testKey = "secret-nuban-key"

func fakeNuban(t *testing.T, status int, body string) (*httptest.Server, *string) {
	t.Helper()
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path + "?" + r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &gotPath
}

func TestNubanResolve(t *testing.T) {
	ctx := context.Background()

	t.Run("hit", func(t *testing.T) {
		srv, gotPath := fakeNuban(t, 200, `[{"account_number":"0123456789","account_name":" ADA OBI ","bank_code":"058","bank_name":"GTBank"}]`)
		acc, err := New(NewNubanResolver(srv.URL+"/", testKey)).Resolve(ctx, "058", "0123456789")
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if acc.AccountName != "ADA OBI" || acc.BankName != "GTBank" || acc.BankCode != "058" || acc.AccountNumber != "0123456789" {
			t.Fatalf("unexpected account %+v", acc)
		}
		if want := "/api/" + testKey + "?acc_no=0123456789&bank_code=058"; *gotPath != want {
			t.Fatalf("request %q, want %q", *gotPath, want)
		}
	})

	t.Run("not found", func(t *testing.T) {
		srv, _ := fakeNuban(t, 200, `{"error":true,"message":"Account number not found"}`)
		_, err := New(NewNubanResolver(srv.URL, testKey)).Resolve(ctx, "058", "0123456789")
		if !errors.Is(err, ErrAccountNotFound) {
			t.Fatalf("expected ErrAccountNotFound, got %v", err)
		}
	})

	t.Run("empty array", func(t *testing.T) {
		srv, _ := fakeNuban(t, 200, `[]`)
		_, err := New(NewNubanResolver(srv.URL, testKey)).Resolve(ctx, "058", "0123456789")
		if !errors.Is(err, ErrAccountNotFound) {
			t.Fatalf("expected ErrAccountNotFound, got %v", err)
		}
	})

	t.Run("bad api key is unavailable, not not-found", func(t *testing.T) {
		srv, _ := fakeNuban(t, 200, `{"error":true,"message":"Invalid API key"}`)
		_, err := New(NewNubanResolver(srv.URL, testKey)).Resolve(ctx, "058", "0123456789")
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("expected ErrUnavailable, got %v", err)
		}
	})

	t.Run("http error", func(t *testing.T) {
		srv, _ := fakeNuban(t, 502, `bad gateway`)
		_, err := New(NewNubanResolver(srv.URL, testKey)).Resolve(ctx, "058", "0123456789")
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("expected ErrUnavailable, got %v", err)
		}
	})

	t.Run("unreachable never leaks the key", func(t *testing.T) {
		srv, _ := fakeNuban(t, 200, `[]`)
		url := srv.URL
		srv.Close()
		_, err := New(NewNubanResolver(url, testKey)).Resolve(ctx, "058", "0123456789")
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("expected ErrUnavailable, got %v", err)
		}
		if strings.Contains(err.Error(), testKey) {
			t.Fatalf("error leaks the API key: %v", err)
		}
	})
}

func TestResolveValidation(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer srv.Close()
	svc := New(NewNubanResolver(srv.URL, testKey))
	for _, c := range []struct{ bank, acct string }{
		{"058", "012345678"},   // 9 digits
		{"058", "01234567890"}, // 11 digits
		{"058", "01234567a9"},
		{"58", "0123456789"},
		{"0580000", "0123456789"},
		{"GTB", "0123456789"},
		{"", ""},
	} {
		if _, err := svc.Resolve(context.Background(), c.bank, c.acct); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("%q/%q: expected ErrInvalidRequest, got %v", c.bank, c.acct, err)
		}
	}
	if called {
		t.Fatal("provider must not be called for malformed input")
	}
}

func TestNotConfigured(t *testing.T) {
	if _, err := New(nil).Resolve(context.Background(), "058", "0123456789"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("expected ErrNotConfigured, got %v", err)
	}
}

func TestSandboxResolver(t *testing.T) {
	svc := New(SandboxResolver{})
	ctx := context.Background()
	acc, err := svc.Resolve(ctx, "058", "0123456781")
	if err != nil || acc.AccountName != "SANDBOX ACCOUNT 6781" {
		t.Fatalf("match: %+v %v", acc, err)
	}
	if _, err := svc.Resolve(ctx, "058", "0123456780"); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
	if _, err := svc.Resolve(ctx, "058", "0123456789"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected unavailable, got %v", err)
	}
}
