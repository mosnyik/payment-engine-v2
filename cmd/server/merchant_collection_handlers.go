package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/sirfi/payment-engine-v2/internal/platform/adminauth"
	"github.com/sirfi/payment-engine-v2/internal/settlement"
	"github.com/sirfi/payment-engine-v2/internal/treasury"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// merchantCollectionHandlers: per-tenant merchant collection settings
// (which assets are paid straight into the tenant's own wallet, the
// wallets, and the WhatsApp number settlement instructions go to).
type merchantCollectionHandlers struct {
	treasury *treasury.Store
}

type merchantCollectionResponse struct {
	CollectionModes map[string]string `json:"collection_modes"`
	WhatsAppPhone   string            `json:"whatsapp_phone"`
	Wallets         map[string]string `json:"wallets"`
	Assets          []string          `json:"supported_assets"`
}

func toMerchantCollectionResponse(mc *treasury.MerchantCollection) merchantCollectionResponse {
	wallets := make(map[string]string, len(mc.Wallets))
	for chain, address := range mc.Wallets {
		wallets[string(chain)] = address
	}
	return merchantCollectionResponse{
		CollectionModes: mc.Modes,
		WhatsAppPhone:   mc.WhatsAppPhone,
		Wallets:         wallets,
		Assets:          treasury.MerchantCollectionAssets(),
	}
}

// GET /v2/admin/tenants/{tenantID}/merchant-collection
func (h *merchantCollectionHandlers) get(w http.ResponseWriter, r *http.Request) {
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenantID"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	mc, err := h.treasury.GetMerchantCollection(r.Context(), tenantID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, toMerchantCollectionResponse(mc))
}

// PUT /v2/admin/tenants/{tenantID}/merchant-collection
//
//	{"collection_modes": {"BTC": "merchant"}, "whatsapp_phone": "+234...",
//	 "wallets": {"bitcoin": "bc1q..."}}
//
// Every field is optional; what's sent is merged into the current settings,
// which are validated as they'll be afterwards. "platform" turns merchant
// mode off for an asset; an empty wallet removes it. Nothing is saved if
// any check fails — the 400 lists every problem.
func (h *merchantCollectionHandlers) update(w http.ResponseWriter, r *http.Request) {
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenantID"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var req struct {
		CollectionModes map[string]string `json:"collection_modes"`
		WhatsAppPhone   *string           `json:"whatsapp_phone"`
		Wallets         map[string]string `json:"wallets"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	update := treasury.MerchantCollectionUpdate{Modes: req.CollectionModes, WhatsAppPhone: req.WhatsAppPhone}
	if req.Wallets != nil {
		update.Wallets = make(map[wallet.Chain]string, len(req.Wallets))
		for chain, address := range req.Wallets {
			update.Wallets[wallet.Chain(chain)] = address
		}
	}

	mc, err := h.treasury.UpdateMerchantCollection(r.Context(), tenantID, update)
	var invalid *treasury.MerchantConfigError
	switch {
	case errors.As(err, &invalid):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid merchant collection settings", "problems": invalid.Problems})
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, toMerchantCollectionResponse(mc))
}

// POST /v2/admin/settlements/{settlementID}/complete — marks a settlement
// waiting on a manual payout, on the merchant (merchant collection) or on
// the tenant (tenant payout) as paid; the same compare-and-set as the Telegram "Settlement completed"
// button, so only the first of the two ever wins.
func (h *settlementHandlers) completeSettlement(w http.ResponseWriter, r *http.Request) {
	settlementID, err := uuid.Parse(chi.URLParam(r, "settlementID"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	adminID, ok := adminauth.AdminIDFromContext(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, errors.New("missing admin identity"))
		return
	}
	st, err := h.settlement.ManualSettle(r.Context(), settlementID, "admin:"+adminID.String())
	switch {
	case errors.Is(err, settlement.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
		return
	case errors.Is(err, settlement.ErrNotAwaitingManualPayout):
		writeErr(w, http.StatusConflict, err)
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, toSettlementResponse(st))
}

// GET /v2/webhooks/whatsapp — Meta's one-time callback URL verification.
func (h *settlementHandlers) verifyWhatsAppWebhook(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	challenge, ok := h.settlement.VerifyWhatsAppSubscription(q.Get("hub.mode"), q.Get("hub.verify_token"), q.Get("hub.challenge"))
	if !ok {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(challenge))
}

// POST /v2/webhooks/whatsapp — merchants' replies to settlement
// instructions, forwarded to the ops Telegram chats. Verified with
// X-Hub-Signature-256; a non-2xx makes Meta redeliver.
func (h *settlementHandlers) handleWhatsAppWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	err = h.settlement.HandleWhatsAppWebhook(r.Context(), r.Header.Get("X-Hub-Signature-256"), body)
	switch {
	case errors.Is(err, settlement.ErrWhatsAppDisabled):
		writeErr(w, http.StatusServiceUnavailable, err)
		return
	case errors.Is(err, settlement.ErrInvalidWhatsAppSignature):
		writeErr(w, http.StatusUnauthorized, err)
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}
