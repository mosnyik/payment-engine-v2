package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/sirfi/payment-engine-v2/internal/platform/gateway"
)

func TestDocsVisibility(t *testing.T) {
	t.Chdir("../..")
	for _, production := range []bool{true, false} {
		r := chi.NewRouter()
		r.Use(methodNotAllowedMiddleware(r))
		registerDocs(r, production)
		api := chi.NewRouter()
		api.Use(gateway.HMACMiddleware(nil, 0, nil))
		api.Post("/sessions", func(w http.ResponseWriter, r *http.Request) {
			t.Fatal("unsigned request reached the payment handler")
		})
		r.Mount("/v2", api)
		unsigned := httptest.NewRecorder()
		r.ServeHTTP(unsigned, httptest.NewRequest(http.MethodPost, "/v2/sessions", nil))
		if unsigned.Code != http.StatusUnauthorized {
			t.Fatalf("unsigned session request returned %d", unsigned.Code)
		}
		get := func(path string) string {
			t.Helper()
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			if w.Code != http.StatusOK {
				t.Fatalf("production=%t GET %s returned %d", production, path, w.Code)
			}
			return w.Body.String()
		}
		if !strings.Contains(get("/v2/docs"), "/v2/docs/openapi.yaml") {
			t.Fatal("Swagger UI does not reference the specification")
		}
		spec := get("/v2/docs/openapi.yaml")
		for _, path := range []string{"/sessions:", "/sessions/{sessionID}/payout:", "/rate/{fiatCurrency}:", "/kyc/verify:", "/banks/resolve:", "/portal/corridors:"} {
			if !strings.Contains(spec, "  "+path) {
				t.Errorf("missing path %s", path)
			}
		}
		for _, internal := range []string{"/admin/", "/webhooks/", "adminAuth", "AdminSession", "HDParent", "AuditLogEntry", "ComplianceCase", "Discrepancy", "mnemonic"} {
			if strings.Contains(spec, internal) == production {
				t.Errorf("production=%t unexpected visibility of %q", production, internal)
			}
		}
		if production && (!strings.Contains(spec, "/portal/webhook:") || !strings.Contains(spec, "X-Webhook-Signature")) {
			t.Error("missing tenant webhook documentation")
		}
	}
}
