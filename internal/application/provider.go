package application

import (
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// ProviderRequest has exactly the four provider fields; never description.
type ProviderRequest struct {
	AccountID string
	Type      domain.Type
	Amount    domain.Money
	Currency  string
}

// NewProviderRequest builds the provider request from a validated transaction.
func NewProviderRequest(tx domain.Transaction) ProviderRequest {
	return ProviderRequest{
		AccountID: tx.AccountID(),
		Type:      tx.Type(),
		Amount:    tx.Amount(),
		Currency:  tx.Currency(),
	}
}

// ProviderOutcome is the answer the provider confirmed.
type ProviderOutcome string

// Confirmed provider outcomes (spec §6.2).
const (
	OutcomeApproved ProviderOutcome = "APPROVED"
	OutcomeRejected ProviderOutcome = "REJECTED"
)

// ProviderResult is a valid provider answer (spec §6.2).
type ProviderResult struct {
	Outcome ProviderOutcome

	TransactionID string
	Balance       domain.Money
	ExecutedAt    time.Time

	Code    string
	Message string
}
