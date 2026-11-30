package httpapi

import (
	"net/url"
	"strconv"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// createTransactionRequest is the body of POST /transactions (spec §5.1).
type createTransactionRequest struct {
	AccountID   string        `json:"accountId"`
	Type        string        `json:"type"`
	Amount      *domain.Money `json:"amount"`
	Currency    string        `json:"currency"`
	Description *string       `json:"description"`
}

func (r createTransactionRequest) command() application.ExecuteCommand {
	return application.ExecuteCommand{
		AccountID:   r.AccountID,
		Type:        domain.Type(r.Type),
		Amount:      r.Amount,
		Currency:    r.Currency,
		Description: r.Description,
	}
}

// transactionResponse is the API transaction; only the failure fields
// (an extension) are omitted when empty.
type transactionResponse struct {
	ID                    string        `json:"id"`
	AccountID             string        `json:"accountId"`
	Type                  string        `json:"type"`
	Amount                domain.Money  `json:"amount"`
	Currency              string        `json:"currency"`
	Description           *string       `json:"description"`
	Status                string        `json:"status"`
	ProviderTransactionID *string       `json:"providerTransactionId"`
	BalanceAfter          *domain.Money `json:"balanceAfter"`
	FailureCode           string        `json:"failureCode,omitempty"`
	FailureMessage        string        `json:"failureMessage,omitempty"`
	CreatedAt             time.Time     `json:"createdAt"`
}

func newTransactionResponse(tx domain.Transaction) transactionResponse {
	res := transactionResponse{
		ID:             tx.ID(),
		AccountID:      tx.AccountID(),
		Type:           string(tx.Type()),
		Amount:         tx.Amount(),
		Currency:       tx.Currency(),
		Status:         string(tx.Status()),
		FailureCode:    tx.FailureCode(),
		FailureMessage: tx.FailureMessage(),
		CreatedAt:      tx.CreatedAt().UTC(),
	}
	if d, ok := tx.Description(); ok {
		res.Description = &d
	}
	if id := tx.ProviderTransactionID(); id != "" {
		res.ProviderTransactionID = &id
	}
	if b, ok := tx.BalanceAfter(); ok {
		res.BalanceAfter = &b
	}
	return res
}

// pageResponse is the body of GET /transactions (spec §5.2).
type pageResponse struct {
	Data    []transactionResponse `json:"data"`
	Page    int                   `json:"page"`
	Limit   int                   `json:"limit"`
	HasNext bool                  `json:"hasNext"`
}

func newPageResponse(res application.ListResult) pageResponse {
	data := make([]transactionResponse, 0, len(res.Items))
	for _, tx := range res.Items {
		data = append(data, newTransactionResponse(tx))
	}
	return pageResponse{Data: data, Page: res.Page, Limit: res.Limit, HasNext: res.HasNext}
}

// parseListQuery only rejects non-integers; the use case validates the rest.
func parseListQuery(values url.Values) (application.ListQuery, error) {
	var (
		q    application.ListQuery
		errs []domain.FieldError
	)
	invalid := func(field, msg string) {
		errs = append(errs, domain.FieldError{Code: domain.CodeInvalidRequest, Field: field, Message: msg})
	}
	single := func(name string) *string {
		if !values.Has(name) {
			return nil
		}
		return new(values.Get(name))
	}
	integer := func(name string) *int {
		v := single(name)
		if v == nil {
			return nil
		}
		n, err := strconv.Atoi(*v)
		if err != nil {
			invalid(name, name+" must be an integer")
			return nil
		}
		return &n
	}

	q.AccountID = single("accountId")
	if v := single("status"); v != nil {
		q.Status = new(domain.Status(*v))
	}
	if v := single("type"); v != nil {
		q.Type = new(domain.Type(*v))
	}
	q.Page = integer("page")
	q.Limit = integer("limit")

	if len(errs) > 0 {
		return application.ListQuery{}, &domain.ValidationError{Kind: domain.ErrInvalidRequest, Errors: errs}
	}
	return q, nil
}
