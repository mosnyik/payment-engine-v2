package main

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/sirfi/payment-engine-v2/internal/platform/adminauth"
	"github.com/sirfi/payment-engine-v2/internal/treasury"
	"github.com/sirfi/payment-engine-v2/internal/treasury/wallet"
)

// hdWalletHandlers: the platform HD wallet's fixed addresses and each
// tenant's HD parent. No endpoint ever returns a mnemonic.
type hdWalletHandlers struct {
	treasury *treasury.Store
	admin    *adminauth.Store
}

func chainMap(in map[wallet.Chain]string) map[string]string {
	out := make(map[string]string, len(in))
	for chain, address := range in {
		out[string(chain)] = address
	}
	return out
}

type hdParentResponse struct {
	Source         string            `json:"source"` // "platform" or "tenant_supplied"
	SetAt          *time.Time        `json:"set_at,omitempty"`
	SweepAddresses map[string]string `json:"sweep_addresses"`
}

func writeHDErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, treasury.ErrHDWalletNotInitialized):
		writeErr(w, http.StatusServiceUnavailable, errors.New("HD wallet not configured (HD_SEED_PHRASE_ENCRYPTED / HD_SEED_ENCRYPTION_KEY)"))
	case errors.Is(err, treasury.ErrTenantNotFound):
		writeErr(w, http.StatusNotFound, err)
	case errors.Is(err, treasury.ErrInvalidMnemonic):
		writeErr(w, http.StatusBadRequest, err)
	case errors.Is(err, treasury.ErrHDParentInUse):
		writeErr(w, http.StatusConflict, err)
	default:
		writeErr(w, http.StatusInternalServerError, err)
	}
}

func toHDParentResponse(view *treasury.HDParentView) hdParentResponse {
	return hdParentResponse{
		Source:         view.Source,
		SetAt:          view.SetAt,
		SweepAddresses: chainMap(view.SweepAddresses),
	}
}

func writeHDParent(w http.ResponseWriter, view *treasury.HDParentView) {
	writeJSON(w, http.StatusOK, toHDParentResponse(view))
}

// logParentChange records who changed a tenant's parent (never the
// mnemonic — only where sweeps now go).
func (h *hdWalletHandlers) logParentChange(r *http.Request, action string, tenantID uuid.UUID, view *treasury.HDParentView) {
	if h.admin == nil {
		return
	}
	if adminID, ok := adminauth.AdminIDFromContext(r.Context()); ok {
		if err := h.admin.LogAction(r.Context(), adminID, action, tenantID.String(), toHDParentResponse(view)); err != nil {
			log.Printf("admin: %s for tenant %s done but audit log write failed: %v", action, tenantID, err)
		}
	}
}

// GET /v2/admin/hd-wallet — where platform-branch sweeps land, and the
// gas wallet to fund for token sweeps.
func (h *hdWalletHandlers) platform(w http.ResponseWriter, r *http.Request) {
	pw, err := h.treasury.GetPlatformHDWallet()
	if err != nil {
		writeHDErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"main_addresses": chainMap(pw.MainAddresses),
		"gas_addresses":  chainMap(pw.GasAddresses),
	})
}

// GET /v2/admin/tenants/{tenantID}/hd-parent
func (h *hdWalletHandlers) getParent(w http.ResponseWriter, r *http.Request) {
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenantID"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	view, err := h.treasury.GetTenantHDParent(r.Context(), tenantID)
	if err != nil {
		writeHDErr(w, err)
		return
	}
	writeHDParent(w, view)
}

// PUT /v2/admin/tenants/{tenantID}/hd-parent  {"mnemonic": "word1 ... word24"}
//
// The tenant's own BIP39 mnemonic becomes the parent of their new deposit
// addresses, and those addresses' sweeps go to its main address. Stored
// encrypted; never returned.
func (h *hdWalletHandlers) setParent(w http.ResponseWriter, r *http.Request) {
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenantID"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var req struct {
		Mnemonic string `json:"mnemonic"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	view, err := h.treasury.SetTenantHDParent(r.Context(), tenantID, req.Mnemonic)
	if err != nil {
		writeHDErr(w, err)
		return
	}
	h.logParentChange(r, "tenant.hd_parent.set", tenantID, view)
	writeHDParent(w, view)
}

// DELETE /v2/admin/tenants/{tenantID}/hd-parent — back to the tenant's
// branch of the platform seed. Addresses already derived from the removed
// parent keep sweeping to it.
func (h *hdWalletHandlers) clearParent(w http.ResponseWriter, r *http.Request) {
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenantID"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	view, err := h.treasury.ClearTenantHDParent(r.Context(), tenantID)
	if err != nil {
		writeHDErr(w, err)
		return
	}
	h.logParentChange(r, "tenant.hd_parent.clear", tenantID, view)
	writeHDParent(w, view)
}
