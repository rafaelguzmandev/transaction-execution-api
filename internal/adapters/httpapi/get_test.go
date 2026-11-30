package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

func TestGet_FR10_PassesEveryFilterAndThePaginationToTheUseCase(t *testing.T) {
	tests := []struct {
		name   string
		target string
		want   application.ListQuery
	}{
		{name: "no parameters", target: "/transactions"},
		{
			name:   "all parameters",
			target: "/transactions?accountId=acc-123456&status=UNKNOWN&type=DEBIT&page=2&limit=10",
			want: application.ListQuery{
				AccountID: new("acc-123456"), Status: new(domain.StatusUnknown), Type: new(domain.TypeDebit),
				Page: new(2), Limit: new(10),
			},
		},
		{
			// Range checks belong to the use case: they reach it untouched.
			name:   "present but invalid values pass through",
			target: "/transactions?accountId=&status=FOO&type=credit&page=0&limit=101",
			want: application.ListQuery{
				AccountID: new(""), Status: new(domain.Status("FOO")), Type: new(domain.Type("credit")),
				Page: new(0), Limit: new(101),
			},
		},
		{
			name:   "escaped account id",
			target: "/transactions?accountId=acc%20with%2Fslash",
			want:   application.ListQuery{AccountID: new("acc with/slash")},
		},
		{
			name:   "unknown parameters are ignored",
			target: "/transactions?sort=asc&status=EXECUTED",
			want:   application.ListQuery{Status: new(domain.StatusExecuted)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newServer()

			rec := s.get(tt.target)

			assertStatus(t, rec, http.StatusOK)
			if s.list.calls != 1 {
				t.Fatalf("use case calls = %d, want 1", s.list.calls)
			}
			got := s.list.got
			if !samePtr(got.AccountID, tt.want.AccountID) || !samePtr(got.Status, tt.want.Status) ||
				!samePtr(got.Type, tt.want.Type) || !samePtr(got.Page, tt.want.Page) || !samePtr(got.Limit, tt.want.Limit) {
				t.Errorf("query = %s, want %s", fmtQuery(got), fmtQuery(tt.want))
			}
		})
	}
}

func samePtr[T comparable](a, b *T) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func fmtQuery(q application.ListQuery) string {
	return fmt.Sprintf("{accountId:%v status:%v type:%v page:%v limit:%v}",
		deref(q.AccountID), deref(q.Status), deref(q.Type), deref(q.Page), deref(q.Limit))
}

func TestGet_FR10_WritesThePageEnvelopeWithFullTransactions(t *testing.T) {
	s := newServer()
	s.list.res = application.ListResult{
		Items:   []domain.Transaction{executedTx(t), rejectedTx(t)},
		Page:    2,
		Limit:   2,
		HasNext: true,
	}

	rec := s.get("/transactions?page=2&limit=2")

	assertStatus(t, rec, http.StatusOK)
	assertContentType(t, rec, "application/json")
	assertJSON(t, rec.Body.Bytes(), `{
	  "data": [
	    `+challengeResponse+`,
	    {
	      "id": "tx-rejected",
	      "accountId": "acc-123456",
	      "type": "DEBIT",
	      "amount": 1500.00,
	      "currency": "MXN",
	      "description": null,
	      "status": "REJECTED",
	      "providerTransactionId": null,
	      "balanceAfter": null,
	      "failureCode": "INSUFFICIENT_FUNDS",
	      "failureMessage": "The account does not have enough balance to complete the transaction",
	      "createdAt": "2025-03-15T10:30:00Z"
	    }
	  ],
	  "page": 2,
	  "limit": 2,
	  "hasNext": true
	}`)
}

func TestGet_FR10_EmptyPageHasAnEmptyArray(t *testing.T) {
	s := newServer()
	s.list.res = application.ListResult{Items: nil, Page: 1, Limit: 20}

	rec := s.get("/transactions?status=FAILED")

	assertStatus(t, rec, http.StatusOK)
	assertJSON(t, rec.Body.Bytes(), `{"data": [], "page": 1, "limit": 20, "hasNext": false}`)
}

// S-16 values that are not even integers, or repeated parameters, are
// rejected by the handler before the use case.
func TestGet_FR10_S16_RejectsUnparsableParametersWith400(t *testing.T) {
	tests := []struct {
		name      string
		target    string
		wantField string
	}{
		{name: "page not a number", target: "/transactions?page=abc", wantField: "page"},
		{name: "page empty", target: "/transactions?page=", wantField: "page"},
		{name: "limit decimal", target: "/transactions?limit=1.5", wantField: "limit"},
		{name: "limit overflow", target: "/transactions?limit=99999999999999999999", wantField: "limit"},
		{name: "status repeated", target: "/transactions?status=EXECUTED&status=UNKNOWN", wantField: "status"},
		{name: "accountId repeated", target: "/transactions?accountId=a&accountId=b", wantField: "accountId"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newServer()

			rec := s.get(tt.target)

			assertStatus(t, rec, http.StatusBadRequest)
			assertContentType(t, rec, "application/problem+json")
			if s.list.calls != 0 {
				t.Errorf("use case calls = %d, want 0", s.list.calls)
			}
			p := decodeProblem(t, rec.Body.Bytes())
			if p.Type != "/problems/invalid-request" || len(p.Errors) != 1 ||
				p.Errors[0].Code != "INVALID_REQUEST" || p.Errors[0].Field != tt.wantField {
				t.Errorf("problem = %+v, want one INVALID_REQUEST on %q", p, tt.wantField)
			}
		})
	}
}

func TestGet_FR10_S16_MapsUseCaseValidationErrorsTo400(t *testing.T) {
	s := newServer()
	s.list.err = &domain.ValidationError{Kind: domain.ErrInvalidRequest, Errors: []domain.FieldError{
		{Code: domain.CodeInvalidRequest, Field: "limit", Message: "limit must be between 1 and 100"},
		{Code: domain.CodeInvalidRequest, Field: "status", Message: "status must be EXECUTED, REJECTED, FAILED or UNKNOWN"},
	}}

	rec := s.get("/transactions?limit=0&status=FOO")

	assertStatus(t, rec, http.StatusBadRequest)
	assertJSON(t, rec.Body.Bytes(), `{
	  "type": "/problems/invalid-request",
	  "title": "Invalid request",
	  "status": 400,
	  "detail": "The request is malformed or contains invalid fields.",
	  "errors": [
	    {"code": "INVALID_REQUEST", "field": "limit", "message": "limit must be between 1 and 100"},
	    {"code": "INVALID_REQUEST", "field": "status", "message": "status must be EXECUTED, REJECTED, FAILED or UNKNOWN"}
	  ]
	}`)
}

func TestGet_RepositoryErrorIsAGeneric500(t *testing.T) {
	s := newServer()
	s.list.err = fmt.Errorf("list transactions: %w", errors.New("pq: timeout"))

	rec := s.get("/transactions")

	assertStatus(t, rec, http.StatusInternalServerError)
	assertJSON(t, rec.Body.Bytes(), `{"type": "/problems/internal-error", "title": "Internal error", "status": 500}`)
	if l := s.logLine(t, "request failed"); l["level"] != "ERROR" {
		t.Errorf("log level = %v, want ERROR", l["level"])
	}
}
