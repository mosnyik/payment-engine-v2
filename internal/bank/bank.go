// Package bank confirms Nigerian bank account details: given a NUBAN
// account number and a CBN bank code, it returns the account's registered
// name. It backs POST /v2/banks/resolve, so a tenant can show their user
// whose account they typed before creating a session.
package bank

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrInvalidRequest: the account number or bank code is malformed.
	// Checked before any provider call, so a typo is never billed.
	ErrInvalidRequest = errors.New("bank: invalid request")
	// ErrAccountNotFound: the provider says no such account at that bank.
	ErrAccountNotFound = errors.New("bank: account not found")
	// ErrNotConfigured: no lookup provider on this deployment.
	ErrNotConfigured = errors.New("bank account lookup is not configured")
	// ErrUnavailable: the provider is down, slow, or rejecting our key —
	// says nothing about the account.
	ErrUnavailable = errors.New("bank account lookup is temporarily unavailable")
)

// Account is a resolved bank account.
type Account struct {
	AccountNumber string
	AccountName   string
	BankCode      string
	// BankName is the provider's name for the bank; may be empty.
	BankName string
}

// Resolver looks an account up. Implementations return ErrAccountNotFound
// when the provider definitely has no such account, and an error wrapping
// ErrUnavailable for anything else that went wrong.
type Resolver interface {
	Resolve(ctx context.Context, bankCode, accountNumber string) (Account, error)
}

// Service validates input and calls the configured Resolver.
type Service struct {
	resolver Resolver
}

// New builds a Service. resolver may be nil (no provider configured):
// Resolve then returns ErrNotConfigured.
func New(resolver Resolver) *Service {
	return &Service{resolver: resolver}
}

// Resolve checks the format, then looks the account up.
func (s *Service) Resolve(ctx context.Context, bankCode, accountNumber string) (Account, error) {
	bankCode = strings.TrimSpace(bankCode)
	accountNumber = strings.TrimSpace(accountNumber)
	if err := validate(bankCode, accountNumber); err != nil {
		return Account{}, err
	}
	if s == nil || s.resolver == nil {
		return Account{}, ErrNotConfigured
	}
	acc, err := s.resolver.Resolve(ctx, bankCode, accountNumber)
	if err != nil {
		return Account{}, err
	}
	if strings.TrimSpace(acc.AccountName) == "" {
		return Account{}, fmt.Errorf("%w: provider returned no account name", ErrUnavailable)
	}
	if acc.AccountNumber == "" {
		acc.AccountNumber = accountNumber
	}
	if acc.BankCode == "" {
		acc.BankCode = bankCode
	}
	acc.AccountName = strings.TrimSpace(acc.AccountName)
	acc.BankName = strings.TrimSpace(acc.BankName)
	return acc, nil
}

func validate(bankCode, accountNumber string) error {
	var problems []string
	if len(accountNumber) != 10 || !allDigits(accountNumber) {
		problems = append(problems, "account_number must be a 10-digit NUBAN")
	}
	// CBN codes are 3 digits for banks, 5–6 for microfinance and mobile
	// money operators.
	if len(bankCode) < 3 || len(bankCode) > 6 || !allDigits(bankCode) {
		problems = append(problems, "bank_code must be 3 to 6 digits")
	}
	if len(problems) > 0 {
		return fmt.Errorf("%w: %s", ErrInvalidRequest, strings.Join(problems, "; "))
	}
	return nil
}

func allDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}
