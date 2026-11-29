package application

import (
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// ProviderRequest is what is sent to POST /provider/v1/execute. It has exactly
// the four fields of the provider contract (spec §5.3): description is never
// sent, and a test fails if a field is added.
type ProviderRequest struct {
	AccountID string
	Type      domain.Type
	Amount    domain.Money
	Currency  string
}

// NewProviderRequest builds the provider request from a transaction that
// already passed format and business-rule validation.
func NewProviderRequest(tx domain.Transaction) ProviderRequest {
	return ProviderRequest{
		AccountID: tx.AccountID(),
		Type:      tx.Type(),
		Amount:    tx.Amount(),
		Currency:  tx.Currency(),
	}
}

// ProviderOutcome is the answer the provider confirmed. Anything that is not
// a confirmed approval or rejection is a technical error, not an outcome.
type ProviderOutcome string

// Confirmed provider outcomes (spec §6.2).
const (
	OutcomeApproved ProviderOutcome = "APPROVED"
	OutcomeRejected ProviderOutcome = "REJECTED"
)

// ProviderResult is a valid answer from the provider, already checked by the
// gateway against spec §6.2. Which fields are set depends on Outcome:
//   - OutcomeApproved: TransactionID (non-empty), Balance and ExecutedAt
//     (zero if the provider did not send a valid one).
//   - OutcomeRejected: Code (non-empty, opaque) and Message (optional).
type ProviderResult struct {
	Outcome ProviderOutcome

	TransactionID string
	Balance       domain.Money
	ExecutedAt    time.Time

	Code    string
	Message string
}
