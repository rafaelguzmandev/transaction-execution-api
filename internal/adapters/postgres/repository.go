package postgres

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// TransactionRepository implements application.TransactionRepository on
// PostgreSQL. Money is stored as BIGINT cents and every optional value as
// NULL when absent.
type TransactionRepository struct {
	pool *pgxpool.Pool
}

// NewTransactionRepository builds the repository on an open pool.
func NewTransactionRepository(pool *pgxpool.Pool) *TransactionRepository {
	return &TransactionRepository{pool: pool}
}

// columns is the order shared by the INSERT values, the SELECT list and the
// Scan in scanTransaction: one list, so the three cannot drift apart.
const columns = `id, account_id, type, amount_cents, currency, description, status,
  provider_transaction_id, balance_after_cents, failure_code, failure_message,
  provider_executed_at, created_at`

// ON CONFLICT (id) DO NOTHING makes Save idempotent: the Execute use case
// retries the INSERT with the same id (ADR-0005), and a retry after an INSERT
// that did commit must neither fail nor overwrite the saved row.
const insertSQL = `
INSERT INTO transactions (` + columns + `)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
ON CONFLICT (id) DO NOTHING`

// Save inserts tx. Saving the same id again is a no-op. An unresolved
// transaction (empty status) is rejected by the table's CHECK constraints.
func (r *TransactionRepository) Save(ctx context.Context, tx domain.Transaction) error {
	var description *string
	if d, ok := tx.Description(); ok {
		description = &d
	}
	var balance *int64
	if b, ok := tx.BalanceAfter(); ok {
		balance = (*int64)(&b)
	}
	var executedAt *time.Time
	if at, ok := tx.ProviderExecutedAt(); ok {
		executedAt = &at
	}

	_, err := r.pool.Exec(ctx, insertSQL,
		tx.ID(), tx.AccountID(), string(tx.Type()), int64(tx.Amount()), tx.Currency(),
		description, string(tx.Status()),
		nullIfEmpty(tx.ProviderTransactionID()), balance,
		nullIfEmpty(tx.FailureCode()), nullIfEmpty(tx.FailureMessage()),
		executedAt, tx.CreatedAt(),
	)
	if err != nil {
		// No id here: the caller's PersistenceError already names it.
		return fmt.Errorf("insert transaction: %w", err)
	}
	return nil
}

const selectSQL = `
SELECT ` + columns + `
FROM transactions`

// List returns the rows matching f in createdAt DESC, id DESC order (id breaks
// ties so pages are stable), skipping p.Offset rows and returning at most
// p.Limit. Filters are combined with AND; only their values travel as
// parameters, never concatenated into the SQL.
func (r *TransactionRepository) List(ctx context.Context, f application.ListFilter, p application.Page) ([]domain.Transaction, error) {
	var (
		conds []string
		args  []any
	)
	where := func(column string, value any) {
		args = append(args, value)
		conds = append(conds, fmt.Sprintf("%s = $%d", column, len(args)))
	}
	if f.AccountID != "" {
		where("account_id", f.AccountID)
	}
	if f.Status != "" {
		where("status", string(f.Status))
	}
	if f.Type != "" {
		where("type", string(f.Type))
	}

	var sql strings.Builder
	sql.WriteString(selectSQL)
	if len(conds) > 0 {
		sql.WriteString("\nWHERE ")
		sql.WriteString(strings.Join(conds, " AND "))
	}
	args = append(args, p.Limit, p.Offset)
	fmt.Fprintf(&sql, "\nORDER BY created_at DESC, id DESC\nLIMIT $%d OFFSET $%d", len(args)-1, len(args))

	rows, err := r.pool.Query(ctx, sql.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("query transactions: %w", err)
	}
	txs, err := pgx.CollectRows(rows, scanTransaction)
	if err != nil {
		return nil, fmt.Errorf("read transactions: %w", err)
	}
	return txs, nil
}

// scanTransaction rebuilds a row through the domain constructor and Mark*
// methods, so a row is accepted only if it satisfies the same invariants the
// domain enforces when the transaction is created. The table's CHECKs cover
// the outcome invariants but not the request format (lengths, spaces): a row
// written outside the service that breaks the format fails the page that
// holds it, a 500 instead of data the domain would never have produced.
func scanTransaction(row pgx.CollectableRow) (domain.Transaction, error) {
	var (
		id, accountID, txType, currency, status string
		amount                                  int64
		description, providerTxID               *string
		failureCode, failureMessage             *string
		balance                                 *int64
		executedAt                              *time.Time
		createdAt                               time.Time
	)
	if err := row.Scan(&id, &accountID, &txType, &amount, &currency, &description, &status,
		&providerTxID, &balance, &failureCode, &failureMessage, &executedAt, &createdAt); err != nil {
		return domain.Transaction{}, err
	}

	money := domain.Money(amount)
	tx, err := domain.NewTransaction(domain.NewTransactionParams{
		ID:          id,
		AccountID:   accountID,
		Type:        domain.Type(txType),
		Amount:      &money,
		Currency:    currency,
		Description: description,
		CreatedAt:   createdAt,
	})
	if err != nil {
		return domain.Transaction{}, fmt.Errorf("rebuild transaction %s: %w", id, err)
	}

	code, msg := deref(failureCode), deref(failureMessage)
	switch domain.Status(status) {
	case domain.StatusExecuted:
		// A NULL provider_executed_at becomes the zero time: "not sent".
		tx, err = tx.MarkExecuted(deref(providerTxID), domain.Money(deref(balance)), deref(executedAt))
	case domain.StatusRejected:
		tx, err = tx.MarkRejected(code, msg)
	case domain.StatusFailed:
		tx, err = tx.MarkFailed(code, msg)
	case domain.StatusUnknown:
		tx, err = tx.MarkUnknown(code, msg)
	default:
		err = fmt.Errorf("unknown status %q", status)
	}
	if err != nil {
		return domain.Transaction{}, fmt.Errorf("rebuild transaction %s: %w", id, err)
	}
	return tx, nil
}

// nullIfEmpty maps the domain's "" (absent) to SQL NULL.
func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// deref maps SQL NULL back to the zero value the domain uses for "absent".
func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
