package application

import (
	"context"
	"errors"
	"testing"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// C-01: text PostgreSQL cannot store is a format error (400) found before the
// provider is called, so no money moves and nothing is persisted.
func TestExecute_FR01_C01_UnstorableTextNeverReachesProviderNorRepository(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*ExecuteCommand)
	}{
		{"accountId with NUL", func(c *ExecuteCommand) { c.AccountID = "ACC\x00001" }},
		{"description with NUL", func(c *ExecuteCommand) { d := "Payroll\x00"; c.Description = &d }},
		{"description invalid UTF-8", func(c *ExecuteCommand) { d := "Payroll\xff"; c.Description = &d }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, approved(), nil)
			cmd := validCommand(t)
			tt.mutate(&cmd)

			tx, err := h.uc.Execute(context.Background(), cmd)

			if !errors.Is(err, domain.ErrInvalidRequest) {
				t.Fatalf("Execute() error = %v, want ErrInvalidRequest", err)
			}
			if tx != (domain.Transaction{}) {
				t.Errorf("Execute() tx = %+v, want zero Transaction", tx)
			}
			h.assertCalls(t, 0, 0)
		})
	}
}

// A gateway that breaks its contract and returns unstorable text still ends
// in a persisted UNKNOWN (ADR-0006), never in a failed INSERT.
func TestExecute_FR11_C01_UnstorableProviderTextIsUnknown(t *testing.T) {
	approvedNUL := approved()
	approvedNUL.TransactionID = "txn\x00789"
	for _, tt := range []struct {
		name string
		res  ProviderResult
	}{
		{"transactionId with NUL", approvedNUL},
		{"code with NUL", rejected("INSUFFICIENT\x00FUNDS", "")},
		{"message with NUL", rejected("INSUFFICIENT_FUNDS", "no\x00funds")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, tt.res, nil)

			tx, err := h.uc.Execute(context.Background(), validCommand(t))

			if !errors.Is(err, ErrProviderInvalidResponse) {
				t.Fatalf("Execute() error = %v, want ErrProviderInvalidResponse", err)
			}
			if tx.Status() != domain.StatusUnknown || tx.FailureCode() != FailureCodeProviderInvalidResponse {
				t.Errorf("tx = %s/%s, want UNKNOWN/%s", tx.Status(), tx.FailureCode(), FailureCodeProviderInvalidResponse)
			}
			h.assertCalls(t, 1, 1)
			h.assertPersisted(t, tx)
		})
	}
}
