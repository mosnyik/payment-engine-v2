package main

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/shopspring/decimal"

	"github.com/sirfi/payment-engine-v2/internal/platform/adminauth"
	"github.com/sirfi/payment-engine-v2/internal/rate"
)

// rateSettingsHandlers is admin control over per-currency rate settings
// (internal/rate/settings.go):
//
//	GET   /admin/rates/settings          every currency with saved settings
//	GET   /admin/rates/{fiat}/settings   one currency (defaults if never saved)
//	PATCH /admin/rates/{fiat}/settings   {"spread_percent"?: "1.5", "alert_emails"?: [...]}
//
// spread_percent is taken off the market rate before it's quoted or locked;
// alert_emails is who cmd/ratefetcher emails Quidax failure digests to (it
// re-reads the list on every send, so a change applies without a restart).
type rateSettingsHandlers struct {
	rate  *rate.Store
	admin *adminauth.Store
}

type rateSettingsResponse struct {
	FiatCurrency  string   `json:"fiat_currency"`
	SpreadPercent string   `json:"spread_percent"`
	AlertEmails   []string `json:"alert_emails"`
	// IsDefault: nothing saved yet for this currency; the values shown are
	// the code defaults.
	IsDefault bool    `json:"is_default"`
	UpdatedAt *string `json:"updated_at"`
}

func toRateSettingsResponse(s *rate.Settings) rateSettingsResponse {
	resp := rateSettingsResponse{
		FiatCurrency:  s.FiatCurrency,
		SpreadPercent: s.SpreadPercent.String(),
		AlertEmails:   s.AlertEmails,
		IsDefault:     s.IsDefault(),
	}
	if resp.AlertEmails == nil {
		resp.AlertEmails = []string{}
	}
	if !s.IsDefault() {
		t := s.UpdatedAt.Format(time.RFC3339)
		resp.UpdatedAt = &t
	}
	return resp
}

func (h *rateSettingsHandlers) audit(r *http.Request, action, target string, metadata any) {
	if adminID, ok := adminauth.AdminIDFromContext(r.Context()); ok {
		if err := h.admin.LogAction(r.Context(), adminID, action, target, metadata); err != nil {
			log.Printf("admin: %s %s done but audit log write failed: %v", action, target, err)
		}
	}
}

// GET /admin/rates/settings
func (h *rateSettingsHandlers) list(w http.ResponseWriter, r *http.Request) {
	all, err := h.rate.ListSettings(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]rateSettingsResponse, len(all))
	for i := range all {
		out[i] = toRateSettingsResponse(&all[i])
	}
	writeJSON(w, http.StatusOK, out)
}

// GET /admin/rates/{fiat}/settings
func (h *rateSettingsHandlers) get(w http.ResponseWriter, r *http.Request) {
	fiat := strings.ToUpper(strings.TrimSpace(chi.URLParam(r, "fiat")))
	s, err := h.rate.GetSettings(r.Context(), fiat)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, toRateSettingsResponse(s))
}

// PATCH /admin/rates/{fiat}/settings — only the fields sent are changed;
// alert_emails replaces the whole list ([] clears it).
func (h *rateSettingsHandlers) update(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SpreadPercent *decimal.Decimal `json:"spread_percent"`
		AlertEmails   *[]string        `json:"alert_emails"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.SpreadPercent == nil && req.AlertEmails == nil {
		writeErr(w, http.StatusBadRequest, errors.New("no fields to update (spread_percent, alert_emails)"))
		return
	}

	fiat := strings.ToUpper(strings.TrimSpace(chi.URLParam(r, "fiat")))
	before, err := h.rate.GetSettings(r.Context(), fiat)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	after, err := h.rate.UpdateSettings(r.Context(), fiat, req.SpreadPercent, req.AlertEmails)
	if errors.Is(err, rate.ErrInvalidSettings) {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}

	resp := toRateSettingsResponse(after)
	h.audit(r, "rate_settings.update", after.FiatCurrency, map[string]any{
		"before": toRateSettingsResponse(before),
		"after":  resp,
	})
	writeJSON(w, http.StatusOK, resp)
}
