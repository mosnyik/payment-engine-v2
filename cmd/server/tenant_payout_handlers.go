package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/sirfi/payment-engine-v2/internal/platform/audit"
	"github.com/sirfi/payment-engine-v2/internal/platform/gateway"
	"github.com/sirfi/payment-engine-v2/internal/settlement"
)

// tenantPayoutHandlers serve a tenant's own payout for sessions whose crypto
// it collected (collection_mode "tenant"): what to pay, and its report of
// the outcome.
type tenantPayoutHandlers struct {
	settlement *settlement.Store
}

type platformShareAccount struct {
	Bank          string `json:"bank"`
	AccountNumber string `json:"account_number"`
	AccountName   string `json:"account_name"`
}

type tenantPayoutResponse struct {
	SessionID uuid.UUID `json:"session_id"`
	// awaiting_tenant_payout until the tenant reports it paid, then settled.
	Status       string `json:"status"`
	FiatCurrency string `json:"fiat_currency"`
	// PayoutAmount is what the tenant pays the session's recipient.
	PayoutAmount string `json:"payout_amount"`
	CryptoAsset  string `json:"crypto_asset"`
	CryptoAmount string `json:"crypto_amount"`
	// PlatformShareAmount is our spread, paid by the tenant to
	// PlatformShareAccount.
	PlatformShareAmount    string               `json:"platform_share_amount,omitempty"`
	PlatformShareEstimated bool                 `json:"platform_share_estimated,omitempty"`
	PlatformShareAccount   platformShareAccount `json:"platform_share_account"`
	UpdatedAt              string               `json:"updated_at"`
}

func (h *tenantPayoutHandlers) response(st *settlement.Settlement) tenantPayoutResponse {
	bank, number, name := h.settlement.TenantPayoutAccount()
	resp := tenantPayoutResponse{
		SessionID:              st.SessionID,
		Status:                 string(st.Status),
		FiatCurrency:           st.FiatCurrency,
		PayoutAmount:           st.TenantPayableAmount.String(),
		CryptoAsset:            st.CryptoAsset,
		CryptoAmount:           st.CryptoAmount.String(),
		PlatformShareEstimated: st.MerchantProfitEstimated,
		PlatformShareAccount:   platformShareAccount{Bank: bank, AccountNumber: number, AccountName: name},
		UpdatedAt:              st.UpdatedAt.UTC().Format(time.RFC3339),
	}
	if st.MerchantProfitAmount.Valid {
		resp.PlatformShareAmount = st.MerchantProfitAmount.Decimal.String()
	}
	return resp
}

// tenantAndSession resolves the authenticated tenant and the session id in
// the path.
func tenantAndSession(w http.ResponseWriter, r *http.Request) (uuid.UUID, uuid.UUID, bool) {
	tenantID, ok := gateway.TenantIDFromContext(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, errors.New("missing tenant identity"))
		return uuid.Nil, uuid.Nil, false
	}
	sessionID, err := uuid.Parse(chi.URLParam(r, "sessionID"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return uuid.Nil, uuid.Nil, false
	}
	return tenantID, sessionID, true
}

// writePayoutErr maps the settlement errors to statuses. A session of
// another tenant is "not found", as on GET /v2/sessions/{id}.
func writePayoutErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, settlement.ErrNotFound):
		writeErr(w, http.StatusNotFound, errors.New("session not found"))
	case errors.Is(err, settlement.ErrInvalidPayoutReport):
		writeErr(w, http.StatusBadRequest, err)
	case errors.Is(err, settlement.ErrNotAwaitingTenantPayout):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "no_tenant_payout_waiting"})
	default:
		writeErr(w, http.StatusInternalServerError, err)
	}
}

// GET /v2/sessions/{sessionID}/payout — what the tenant owes for a session
// whose crypto it collected: the recipient's payout and our share.
func (h *tenantPayoutHandlers) get(w http.ResponseWriter, r *http.Request) {
	tenantID, sessionID, ok := tenantAndSession(w, r)
	if !ok {
		return
	}
	st, err := h.settlement.TenantPayout(r.Context(), tenantID, sessionID)
	if err != nil {
		writePayoutErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h.response(st))
}

// POST /v2/sessions/{sessionID}/payout {"status": "paid", "reference": "..."}
// or {"status": "failed", "reason": "...", "reference": "..."} — the tenant
// reports its payout to the recipient. paid settles the session (once;
// again is 409); failed is recorded and the payout stays open.
func (h *tenantPayoutHandlers) report(w http.ResponseWriter, r *http.Request) {
	tenantID, sessionID, ok := tenantAndSession(w, r)
	if !ok {
		return
	}
	var req struct {
		Status    string `json:"status"`
		Reference string `json:"reference"`
		Reason    string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	reportedBy := "tenant:" + tenantID.String()
	if id, ok := audit.IdentityFromContext(r.Context()); ok && id.APIKeyID != nil {
		reportedBy = "api_key:" + id.APIKeyID.String()
	}
	st, err := h.settlement.ReportTenantPayout(r.Context(), tenantID, sessionID, settlement.TenantPayoutReport{
		Outcome: req.Status, Reference: req.Reference, Reason: req.Reason, ReportedBy: reportedBy,
	})
	if err != nil {
		writePayoutErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h.response(st))
}
