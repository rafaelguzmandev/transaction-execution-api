package application

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

func newTestTransaction(t *testing.T) domain.Transaction {
	t.Helper()
	amount := domain.Money(150000)
	description := "must never reach the provider"
	tx, err := domain.NewTransaction(domain.NewTransactionParams{
		ID:          "0192f8a0-0000-7000-8000-000000000001",
		AccountID:   "ACC-001",
		Type:        domain.TypeDebit,
		Amount:      &amount,
		Currency:    "MXN",
		Description: &description,
		CreatedAt:   time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("NewTransaction() error = %v, want nil", err)
	}
	return tx
}

// The provider contract has exactly these four fields (spec §5.3). Adding a
// field here (e.g. Description) must break this test, not reach the provider.
func TestProviderRequest_FR07_HasExactlyFourFields(t *testing.T) {
	rt := reflect.TypeFor[ProviderRequest]()
	var got []string
	for i := range rt.NumField() {
		got = append(got, rt.Field(i).Name)
	}
	want := []string{"AccountID", "Type", "Amount", "Currency"}
	if !slices.Equal(got, want) {
		t.Fatalf("ProviderRequest fields = %v, want %v", got, want)
	}
}

func TestNewProviderRequest_FR07_CopiesOnlyProviderFields(t *testing.T) {
	tx := newTestTransaction(t)

	got := NewProviderRequest(tx)

	want := ProviderRequest{
		AccountID: "ACC-001",
		Type:      domain.TypeDebit,
		Amount:    domain.Money(150000),
		Currency:  "MXN",
	}
	if got != want {
		t.Fatalf("NewProviderRequest() = %+v, want %+v", got, want)
	}
}

func TestProviderOutcome_FR11_Values(t *testing.T) {
	tests := []struct {
		outcome ProviderOutcome
		want    string
	}{
		{OutcomeApproved, "APPROVED"},
		{OutcomeRejected, "REJECTED"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			if string(tt.outcome) != tt.want {
				t.Fatalf("outcome = %q, want %q", tt.outcome, tt.want)
			}
		})
	}
}
