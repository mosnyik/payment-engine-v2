package bank

import (
	"context"
	"fmt"
)

// SandboxResolver answers without calling anyone, for SANDBOX_MODE. The
// outcome is picked by the account number's last digit: 0 not found,
// 9 provider unavailable, anything else a match named "SANDBOX ACCOUNT
// <last four digits>".
type SandboxResolver struct{}

func (SandboxResolver) Resolve(_ context.Context, bankCode, accountNumber string) (Account, error) {
	switch accountNumber[len(accountNumber)-1] {
	case '0':
		return Account{}, ErrAccountNotFound
	case '9':
		return Account{}, fmt.Errorf("%w: sandbox: simulated outage", ErrUnavailable)
	}
	return Account{
		AccountNumber: accountNumber,
		AccountName:   "SANDBOX ACCOUNT " + accountNumber[len(accountNumber)-4:],
		BankCode:      bankCode,
		BankName:      "Sandbox Bank",
	}, nil
}
