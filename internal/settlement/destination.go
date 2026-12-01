package settlement

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/sirfi/payment-engine-v2/internal/corridor"
)

// VerifyPayoutDestination implements session.DestinationVerifier: it checks
// a bank-transfer payout destination when a session is created, before any
// crypto is collected (v1→v2 port item #5).
//
// It applies to NGN corridors whose required_destination_fields include
// account_number and bank_code — other corridors (other currencies, or an
// NGN corridor paying somewhere that isn't a bank account) are left to
// corridor.ValidateDestination's presence check alone.
//
//  1. Format: account_number must be a 10-digit NUBAN, bank_code numeric.
//  2. Live: with Hyparrow enabled, the account is looked up. Hyparrow saying
//     the account or bank doesn't exist rejects the session; Hyparrow being
//     down, slow or misconfigured only logs — the payout re-checks the
//     account anyway, and a provider outage must not block every session.
//
// A rejection wraps corridor.ErrDestinationInvalid. accountName is the
// bank-registered name when the live check ran, else "".
func (s *Store) VerifyPayoutDestination(ctx context.Context, fiatCurrency string, requiredFields []string, destination json.RawMessage) (accountName string, err error) {
	if fiatCurrency != hyparrowSupportedFiatCurrency || !requiresBankDetails(requiredFields) {
		return "", nil
	}
	dest, err := parseBankDestination(destination)
	if err != nil {
		return "", fmt.Errorf("%w: %v", corridor.ErrDestinationInvalid, err)
	}
	if problems := bankDetailProblems(dest); len(problems) > 0 {
		return "", fmt.Errorf("%w: %s", corridor.ErrDestinationInvalid, strings.Join(problems, "; "))
	}

	p, ok := s.providers[HyparrowProviderName].(*hyparrowProvider)
	if !ok || !p.IsEnabled() {
		return "", nil
	}
	name, definite, err := p.inquireAccount(ctx, dest.AccountNumber, dest.BankCode)
	if err != nil {
		if definite {
			return "", fmt.Errorf("%w: bank account %s at bank %s could not be verified: %v", corridor.ErrDestinationInvalid, dest.AccountNumber, dest.BankCode, err)
		}
		log.Printf("settlement: payout destination check skipped (bank lookup unavailable): %v", err)
		return "", nil
	}
	if dest.AccountName != "" && !strings.EqualFold(strings.TrimSpace(name), dest.AccountName) {
		log.Printf("settlement: payout destination name mismatch at creation: destination %q, bank %q", dest.AccountName, name)
	}
	return name, nil
}

func requiresBankDetails(requiredFields []string) bool {
	var account, bank bool
	for _, f := range requiredFields {
		switch f {
		case "account_number":
			account = true
		case "bank_code":
			bank = true
		}
	}
	return account && bank
}

// bankDetailProblems lists what's wrong with an NGN bank destination's
// format, one message per field.
func bankDetailProblems(d bankDestination) []string {
	var problems []string
	if len(d.AccountNumber) != 10 || !allDigits(d.AccountNumber) {
		problems = append(problems, "account_number must be exactly 10 digits")
	}
	if d.BankCode == "" || len(d.BankCode) > 10 || !allDigits(d.BankCode) {
		problems = append(problems, "bank_code must be a numeric bank code")
	}
	return problems
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
