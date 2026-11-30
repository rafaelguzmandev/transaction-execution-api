package application

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// Pagination of GET /transactions (spec §5.2).
const (
	DefaultPage  = 1
	DefaultLimit = 20
	MaxLimit     = 100

	// MaxDepth caps page × limit, the rows a client can page through (H-01).
	// OFFSET walks and discards every skipped row, so its cost grows
	// linearly with the depth: on 1 M rows the deepest page took 750–860 ms,
	// while at this depth the common shapes stay under 25 ms (README §8).
	MaxDepth = 10_000
)

// ListTimeout bounds one GET /transactions query (H-01). It is independent
// of SaveDeadline: a slow listing gives its connection back to the pool long
// before a POST that already executed would run out of time to persist.
const ListTimeout = 2 * time.Second

// ListQuery is the input of GET /transactions, already parsed from the query
// string. A nil field means the parameter was absent; a present but invalid
// value (accountId=, status=FOO, limit=0) is a format error.
type ListQuery struct {
	AccountID *string
	Status    *domain.Status
	Type      *domain.Type
	Page      *int
	Limit     *int
}

// ListResult is one page of transactions. HasNext tells whether a later page
// has at least one row; there is no total count on purpose (A-07).
type ListResult struct {
	Items   []domain.Transaction
	Page    int
	Limit   int
	HasNext bool
}

// List is the GET /transactions use case (FR-10).
type List struct {
	repo    TransactionRepository
	timeout time.Duration
}

// NewList builds the use case. timeout bounds each repository query
// (ListTimeout in production) and must be positive.
func NewList(repo TransactionRepository, timeout time.Duration) *List {
	return &List{repo: repo, timeout: timeout}
}

// List validates q, applies the defaults and returns the requested page in
// createdAt DESC, id DESC order. Invalid parameters return a
// *domain.ValidationError classified as ErrInvalidRequest (400) listing all
// of them, and the repository is not called. A query that outlives the
// use case's timeout returns ErrQueryTimeout.
func (uc *List) List(ctx context.Context, q ListQuery) (ListResult, error) {
	filter, page, limit, err := validateListQuery(q)
	if err != nil {
		return ListResult{}, err
	}

	// The request context has no deadline of its own; this one makes the
	// driver cancel the query and free its pooled connection (H-01).
	qctx, cancel := context.WithTimeout(ctx, uc.timeout)
	defer cancel()
	rows, err := uc.repo.List(qctx, filter, pageWindow(page, limit))
	if err != nil {
		// Decided on the context, not on the driver's error, whose shape
		// differs between a cancelled statement and a closed connection. A
		// caller that went away (context.Canceled) is not our timeout.
		if errors.Is(qctx.Err(), context.DeadlineExceeded) {
			return ListResult{}, fmt.Errorf("list transactions: %w: %w", ErrQueryTimeout, err)
		}
		return ListResult{}, fmt.Errorf("list transactions: %w", err)
	}

	hasNext := len(rows) > limit
	if hasNext {
		rows = rows[:limit]
	}
	if rows == nil {
		// So the handler writes "data": [] rather than null.
		rows = []domain.Transaction{}
	}
	return ListResult{Items: rows, Page: page, Limit: limit, HasNext: hasNext}, nil
}

// pageWindow returns the rows to ask the repository for: the offset comes from
// the requested limit, and one extra row tells whether there is a next page
// without a COUNT(*). validateListQuery guarantees page × limit ≤ MaxDepth,
// so the product cannot overflow.
func pageWindow(page, limit int) Page {
	return Page{Offset: (page - 1) * limit, Limit: limit + 1}
}

func validateListQuery(q ListQuery) (f ListFilter, page, limit int, err error) {
	var errs []domain.FieldError
	invalid := func(field, msg string) {
		errs = append(errs, domain.FieldError{Code: domain.CodeInvalidRequest, Field: field, Message: msg})
	}

	if q.AccountID != nil {
		if fe := domain.ValidateAccountID(*q.AccountID); fe != nil {
			errs = append(errs, *fe)
		}
		f.AccountID = *q.AccountID
	}
	if q.Status != nil {
		if !q.Status.Valid() {
			invalid("status", "status must be EXECUTED, REJECTED, FAILED or UNKNOWN")
		}
		f.Status = *q.Status
	}
	if q.Type != nil {
		if !q.Type.Valid() {
			invalid("type", "type must be CREDIT or DEBIT")
		}
		f.Type = *q.Type
	}

	page, limit = DefaultPage, DefaultLimit
	if q.Page != nil {
		page = *q.Page
		if page < 1 {
			invalid("page", "page must be at least 1")
		}
	}
	limitOK := true
	if q.Limit != nil {
		limit = *q.Limit
		if limit < 1 || limit > MaxLimit {
			invalid("limit", fmt.Sprintf("limit must be between 1 and %d", MaxLimit))
			limitOK = false
		}
	}
	// page × limit ≤ MaxDepth, compared as page ≤ MaxDepth / limit: the
	// product of an arbitrary page would overflow int (M-01), the quotient
	// cannot. With integers this is exact: page·limit ≤ D ⇔ page ≤ ⌊D/limit⌋.
	// Skipped for an invalid limit, which already has its own error.
	if limitOK && page > MaxDepth/limit {
		invalid("page", fmt.Sprintf("page * limit must not exceed %d", MaxDepth))
	}

	if len(errs) > 0 {
		return ListFilter{}, 0, 0, &domain.ValidationError{Kind: domain.ErrInvalidRequest, Errors: errs}
	}
	return f, page, limit, nil
}
