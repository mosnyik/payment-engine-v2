package main

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/sirfi/payment-engine-v2/internal/bank"
	"github.com/sirfi/payment-engine-v2/internal/platform/gateway"
)

type bankHandlers struct {
	bank *bank.Service
}

type bankResolveResponse struct {
	AccountNumber string `json:"account_number"`
	AccountName   string `json:"account_name"`
	BankCode      string `json:"bank_code"`
	BankName      string `json:"bank_name"`
}

// POST /v2/banks/resolve — confirms a Nigerian bank account through Nuban
// and returns its registered name. Tenant HMAC auth, and the key must be
// explicitly granted banks:resolve (every lookup is billed). The account
// name is never logged.
func (h *bankHandlers) resolve(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := gateway.TenantIDFromContext(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, errors.New("missing tenant identity"))
		return
	}

	var req struct {
		BankCode      string `json:"bank_code"`
		AccountNumber string `json:"account_number"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}

	acc, err := h.bank.Resolve(r.Context(), req.BankCode, req.AccountNumber)
	switch {
	case errors.Is(err, bank.ErrInvalidRequest):
		writeErr(w, http.StatusBadRequest, err)
		return
	case errors.Is(err, bank.ErrAccountNotFound):
		writeErr(w, http.StatusNotFound, errors.New("account not found: check the account number and bank code"))
		return
	case errors.Is(err, bank.ErrNotConfigured):
		writeErr(w, http.StatusServiceUnavailable, bank.ErrNotConfigured)
		return
	case errors.Is(err, bank.ErrUnavailable):
		// The detail (provider status, e.g. bad key) is for ops only.
		log.Printf("bank: resolve for tenant %s: %v", tenantID, err)
		writeErr(w, http.StatusServiceUnavailable, bank.ErrUnavailable)
		return
	case err != nil:
		log.Printf("bank: resolve for tenant %s: %v", tenantID, err)
		writeErr(w, http.StatusInternalServerError, errors.New("internal error"))
		return
	}

	writeJSON(w, http.StatusOK, bankResolveResponse{
		AccountNumber: acc.AccountNumber,
		AccountName:   acc.AccountName,
		BankCode:      acc.BankCode,
		BankName:      acc.BankName,
	})
}
