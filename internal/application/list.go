package application

import (
	"context"
	"fmt"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// Pagination of GET /transactions (spec §5.2).
const (
	DefaultPage  = 1
	DefaultLimit = 20
	MaxLimit     = 100
)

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
	repo TransactionRepository
}

// NewList builds the use case.
func NewList(repo TransactionRepository) *List {
	return &List{repo: repo}
}

// List validates q, applies the defaults and returns the requested page in
// createdAt DESC, id DESC order. Invalid parameters return a
// *domain.ValidationError classified as ErrInvalidRequest (400) listing all
// of them, and the repository is not called.
func (uc *List) List(ctx context.Context, q ListQuery) (ListResult, error) {
	filter, page, limit, err := validateListQuery(q)
	if err != nil {
		return ListResult{}, err
	}

	rows, err := uc.repo.List(ctx, filter, pageWindow(page, limit))
	if err != nil {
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
// without a COUNT(*).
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
	if q.Limit != nil {
		limit = *q.Limit
		if limit < 1 || limit > MaxLimit {
			invalid("limit", fmt.Sprintf("limit must be between 1 and %d", MaxLimit))
		}
	}

	if len(errs) > 0 {
		return ListFilter{}, 0, 0, &domain.ValidationError{Kind: domain.ErrInvalidRequest, Errors: errs}
	}
	return f, page, limit, nil
}
