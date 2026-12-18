package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestDocsVisibility(t *testing.T) {
	t.Chdir("../..")
	for _, production := range []bool{true, false} {
		r := chi.NewRouter()
		registerDocs(r, production)
		get := func(path string) string {
			t.Helper()
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			if w.Code != http.StatusOK {
				t.Fatalf("production=%t GET %s returned %d", production, path, w.Code)
			}
			return w.Body.String()
		}
		if !strings.Contains(get("/docs"), "/docs/openapi.yaml") {
			t.Fatal("Swagger UI does not reference the specification")
		}
		spec := get("/docs/openapi.yaml")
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
