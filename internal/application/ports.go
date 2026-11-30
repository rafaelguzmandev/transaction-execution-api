package application

import (
	"context"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// ProviderGateway executes a transaction against the external provider.
// A rejection is a ProviderResult, never an error.
type ProviderGateway interface {
	Execute(ctx context.Context, req ProviderRequest) (ProviderResult, error)
}

// TransactionRepository persists resolved transactions and lists them.
type TransactionRepository interface {
	// Save must be idempotent on tx.ID().
	Save(ctx context.Context, tx domain.Transaction) error
	// List returns rows ordered by createdAt DESC, id DESC.
	List(ctx context.Context, f ListFilter, p Page) ([]domain.Transaction, error)
}

// Clock returns the current time, so tests are deterministic.
type Clock interface {
	Now() time.Time
}

// IDGenerator returns a new transaction id.
type IDGenerator interface {
	NewID() string
}

// ListFilter holds the GET /transactions filters; a zero field is ignored.
type ListFilter struct {
	AccountID string
	Status    domain.Status
	Type      domain.Type
}

// Page is the window of rows the repository returns.
type Page struct {
	Offset int
	Limit  int
}
