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
	// MaxDepth caps page × limit: OFFSET cost grows with depth (README §10).
	MaxDepth = 10_000
)

// ListTimeout bounds one GET /transactions query.
const ListTimeout = 2 * time.Second

// ListQuery is the parsed GET /transactions query; nil means absent.
type ListQuery struct {
	AccountID *string
	Status    *domain.Status
	Type      *domain.Type
	Page      *int
	Limit     *int
}

// ListResult is one page of transactions; there is no total (no COUNT(*)).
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

// NewList builds the use case; timeout bounds each query.
func NewList(repo TransactionRepository, timeout time.Duration) *List {
	return &List{repo: repo, timeout: timeout}
}

// List validates q and returns the page in createdAt DESC, id DESC order.
func (uc *List) List(ctx context.Context, q ListQuery) (ListResult, error) {
	filter, page, limit, err := validateListQuery(q)
	if err != nil {
		return ListResult{}, err
	}

	qctx, cancel := context.WithTimeout(ctx, uc.timeout)
	defer cancel()
	rows, err := uc.repo.List(qctx, filter, pageWindow(page, limit))
	if err != nil {
		// Decided on the context: the driver's error shape varies.
		if errors.Is(qctx.Err(), context.DeadlineExceeded) {
			return ListResult{}, fmt.Errorf("list transactions: %w: %w", ErrQueryTimeout, err)
		}
		return ListResult{}, fmt.Errorf("list transactions: %w", err)
	}

	hasNext := len(rows) > limit
	if hasNext {
		rows = rows[:limit]
	}
	if rows == nil { // "data": [] rather than null
		rows = []domain.Transaction{}
	}
	return ListResult{Items: rows, Page: page, Limit: limit, HasNext: hasNext}, nil
}

// pageWindow asks for one extra row to know whether there is a next page.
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
	// Divided instead of multiplied so a huge page cannot overflow.
	if limitOK && page > MaxDepth/limit {
		invalid("page", fmt.Sprintf("page * limit must not exceed %d", MaxDepth))
	}

	if len(errs) > 0 {
		return ListFilter{}, 0, 0, &domain.ValidationError{Kind: domain.ErrInvalidRequest, Errors: errs}
	}
	return f, page, limit, nil
}
