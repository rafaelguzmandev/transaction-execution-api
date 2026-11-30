package httpapi

import (
	"net/url"
	"strconv"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// createTransactionRequest is the body of POST /transactions (spec §5.1).
// Amount uses *domain.Money so the number is parsed from its exact text,
// never through float64, and a missing amount stays distinguishable from 0.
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

// transactionResponse is a transaction as the API returns it. The 10 fields
// of FR-09 have no omitempty: nullable ones are written as null. Only the
// failure fields, an extension (E-02), are omitted when empty.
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
	// The domain only holds provider data for EXECUTED (spec §5.1).
	if id := tx.ProviderTransactionID(); id != "" {
		res.ProviderTransactionID = &id
	}
	if b, ok := tx.BalanceAfter(); ok {
		res.BalanceAfter = &b
	}
	return res
}

// pageResponse is the body of GET /transactions (A-07, E-05).
type pageResponse struct {
	Data    []transactionResponse `json:"data"`
	Page    int                   `json:"page"`
	Limit   int                   `json:"limit"`
	HasNext bool                  `json:"hasNext"`
}

func newPageResponse(res application.ListResult) pageResponse {
	// Never nil, so an empty page is "data": [] and not null.
	data := make([]transactionResponse, 0, len(res.Items))
	for _, tx := range res.Items {
		data = append(data, newTransactionResponse(tx))
	}
	return pageResponse{Data: data, Page: res.Page, Limit: res.Limit, HasNext: res.HasNext}
}

// parseListQuery reads the GET /transactions parameters. It only rejects
// what cannot be represented in application.ListQuery (non-integers,
// repeated parameters); ranges and enums are validated by the use case.
// Unknown parameters are ignored.
func parseListQuery(values url.Values) (application.ListQuery, error) {
	var (
		q    application.ListQuery
		errs []domain.FieldError
	)
	invalid := func(field, msg string) {
		errs = append(errs, domain.FieldError{Code: domain.CodeInvalidRequest, Field: field, Message: msg})
	}
	// single returns the parameter's value, or nil if absent. A repeated
	// parameter is ambiguous (status=A&status=B is not an OR), so it is an error.
	single := func(name string) *string {
		vs, ok := values[name]
		if !ok {
			return nil
		}
		if len(vs) > 1 {
			invalid(name, name+" must not be repeated")
			return nil
		}
		return &vs[0]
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
