package application

import (
	"context"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// ProviderGateway executes a transaction against the external provider.
// It returns a ProviderResult for a confirmed approval or rejection, and one
// of the technical errors (ErrProviderUnavailable, ErrProviderTimeout,
// ErrProviderInvalidResponse) otherwise. A rejection is never an error.
type ProviderGateway interface {
	Execute(ctx context.Context, req ProviderRequest) (ProviderResult, error)
}

// TransactionRepository persists resolved transactions and lists them.
type TransactionRepository interface {
	// Save inserts tx. It must be idempotent on tx.ID() so it can be retried
	// with the same id (ADR-0005).
	Save(ctx context.Context, tx domain.Transaction) error
	// List returns the matching transactions ordered by createdAt DESC, id
	// DESC, starting at p.Offset() and returning at most p.Limit rows. The
	// caller asks for one extra row to compute hasNext without COUNT(*).
	List(ctx context.Context, f ListFilter, p Page) ([]domain.Transaction, error)
}

// Clock returns the current time. It exists so tests are deterministic: no
// code outside its production implementation calls time.Now().
type Clock interface {
	Now() time.Time
}

// IDGenerator returns a new transaction id (UUIDv7 in production). The id is
// generated before calling the provider so the INSERT can be retried safely.
type IDGenerator interface {
	NewID() string
}

// ListFilter holds the optional filters of GET /transactions. A zero field
// means "do not filter by it".
type ListFilter struct {
	AccountID string
	Status    domain.Status
	Type      domain.Type
}

// Page selects a page of results. Number starts at 1.
type Page struct {
	Number int
	Limit  int
}

// Offset returns how many rows precede this page.
func (p Page) Offset() int { return (p.Number - 1) * p.Limit }
