package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

func TestPost_FR09_ExecutedResponseMatchesTheChallengeExample(t *testing.T) {
	s := newServer()
	s.exec.tx = executedTx(t)

	rec := s.post(challengeRequest)

	assertStatus(t, rec, http.StatusCreated)
	assertContentType(t, rec, "application/json")
	// Exactly the 10 fields of FR-09, with amounts as 2-decimal numbers.
	assertJSON(t, rec.Body.Bytes(), challengeResponse)
}

func TestPost_FR09_RejectedResponseKeepsTheTenFieldsWithNulls(t *testing.T) {
	s := newServer()
	s.exec.tx = rejectedTx(t)

	rec := s.post(`{"accountId":"acc-123456","type":"DEBIT","amount":1500.00,"currency":"MXN"}`)

	assertStatus(t, rec, http.StatusCreated)
	assertContentType(t, rec, "application/json")
	assertJSON(t, rec.Body.Bytes(), `{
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
	}`)
}

func TestPost_FR09_RejectedWithoutMessageOmitsFailureMessage(t *testing.T) {
	s := newServer()
	tx, err := newTx(t, "tx-rejected", domain.TypeDebit, new("")).MarkRejected("INSUFFICIENT_FUNDS", "")
	if err != nil {
		t.Fatal(err)
	}
	s.exec.tx = tx

	rec := s.post(challengeRequest)

	assertStatus(t, rec, http.StatusCreated)
	body := rawObject(t, rec.Body.Bytes())
	if _, ok := body["failureMessage"]; ok {
		t.Errorf("failureMessage present without a provider message: %s", rec.Body)
	}
	if got := string(body["description"]); got != `""` {
		t.Errorf("description = %s, want \"\" (sent empty, not absent)", got)
	}
}

func TestPost_FR01_PassesTheDecodedCommandToTheUseCase(t *testing.T) {
	tests := []struct {
		name string
		body string
		want application.ExecuteCommand
	}{
		{
			name: "challenge example",
			body: challengeRequest,
			want: application.ExecuteCommand{
				AccountID: "acc-123456", Type: domain.TypeCredit, Amount: new(domain.Money(150000)),
				Currency: "MXN", Description: new("Transferencia recibida"),
			},
		},
		{
			name: "description absent",
			body: `{"accountId":"a","type":"DEBIT","amount":10000.00,"currency":"MXN"}`,
			want: application.ExecuteCommand{AccountID: "a", Type: domain.TypeDebit, Amount: new(domain.Money(1000000)), Currency: "MXN"},
		},
		{
			name: "description null",
			body: `{"accountId":"a","type":"DEBIT","amount":1.01,"currency":"MXN","description":null}`,
			want: application.ExecuteCommand{AccountID: "a", Type: domain.TypeDebit, Amount: new(domain.Money(101)), Currency: "MXN"},
		},
		{
			// Format checks that belong to the domain are not duplicated here:
			// missing fields and unknown enum values reach the use case.
			name: "missing fields and invalid values pass through",
			body: `{"type":"TRANSFER","amount":null,"currency":"mxn"}`,
			want: application.ExecuteCommand{Type: "TRANSFER", Currency: "mxn"},
		},
		{
			// Zero and negative are valid Money: rejecting them is a business rule.
			name: "negative amount",
			body: `{"accountId":"a","type":"CREDIT","amount":-0.5,"currency":"MXN"}`,
			want: application.ExecuteCommand{AccountID: "a", Type: domain.TypeCredit, Amount: new(domain.Money(-50)), Currency: "MXN"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newServer()
			s.exec.tx = executedTx(t)

			s.post(tt.body)

			if s.exec.calls != 1 {
				t.Fatalf("use case calls = %d, want 1", s.exec.calls)
			}
			assertCommand(t, s.exec.got, tt.want)
		})
	}
}

func assertCommand(t *testing.T, got, want application.ExecuteCommand) {
	t.Helper()
	if got.AccountID != want.AccountID || got.Type != want.Type || got.Currency != want.Currency {
		t.Errorf("command = %+v, want %+v", got, want)
	}
	if (got.Amount == nil) != (want.Amount == nil) || (got.Amount != nil && *got.Amount != *want.Amount) {
		t.Errorf("amount = %v, want %v", deref(got.Amount), deref(want.Amount))
	}
	if (got.Description == nil) != (want.Description == nil) || (got.Description != nil && *got.Description != *want.Description) {
		t.Errorf("description = %v, want %v", deref(got.Description), deref(want.Description))
	}
}

func deref[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// S-12: bodies the decoder itself must reject, before the use case.
func TestPost_FR01_S12_RejectsInvalidBodiesWith400WithoutCallingTheUseCase(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantField string // "" when the error is about the whole body
	}{
		{name: "malformed JSON", body: `{"accountId":`},
		{name: "empty body", body: ``},
		{name: "only whitespace", body: "  \n"},
		{name: "not an object", body: `[1,2]`},
		{name: "JSON null", body: `null`},
		{name: "two objects", body: challengeRequest + challengeRequest},
		{name: "trailing garbage", body: challengeRequest + ` x`},
		{name: "unknown field", body: `{"accountId":"a","type":"CREDIT","amount":2,"currency":"MXN","extra":1}`, wantField: "extra"},
		{name: "accountId not a string", body: `{"accountId":123,"type":"CREDIT","amount":2,"currency":"MXN"}`, wantField: "accountId"},
		{name: "type not a string", body: `{"accountId":"a","type":1,"amount":2,"currency":"MXN"}`, wantField: "type"},
		{name: "description not a string", body: `{"accountId":"a","type":"CREDIT","amount":2,"currency":"MXN","description":true}`, wantField: "description"},
		{name: "amount as string", body: `{"accountId":"a","type":"CREDIT","amount":"1500.00","currency":"MXN"}`, wantField: "amount"},
		{name: "amount with exponent", body: `{"accountId":"a","type":"CREDIT","amount":1.5e3,"currency":"MXN"}`, wantField: "amount"},
		{name: "amount with 3 decimals", body: `{"accountId":"a","type":"CREDIT","amount":10.001,"currency":"MXN"}`, wantField: "amount"},
		{name: "amount with 3 decimals, trailing zero", body: `{"accountId":"a","type":"CREDIT","amount":10.000,"currency":"MXN"}`, wantField: "amount"},
		{name: "amount out of range", body: `{"accountId":"a","type":"CREDIT","amount":92233720368547758.08,"currency":"MXN"}`, wantField: "amount"},
		// C-01: encoding/json would silently turn invalid UTF-8 into U+FFFD.
		{name: "C01 invalid UTF-8 in description", body: "{\"accountId\":\"a\",\"type\":\"CREDIT\",\"amount\":2,\"currency\":\"MXN\",\"description\":\"caf\xe9\"}"},
		{name: "C01 invalid UTF-8 in accountId", body: "{\"accountId\":\"a\xff\",\"type\":\"CREDIT\",\"amount\":2,\"currency\":\"MXN\"}"},
		{name: "C01 invalid UTF-8 outside strings", body: "{\"accountId\":\"a\",\"type\":\"CREDIT\",\"amount\":2,\"currency\":\"MXN\"}\xff"},
		{name: "body larger than 1 MiB", body: `{"accountId":"a","type":"CREDIT","amount":2,"currency":"MXN","description":"` + strings.Repeat("x", 1<<20) + `"}`},
		{name: "unknown field with nested value", body: `{"accountId":"a","type":"CREDIT","amount":2,"currency":"MXN","meta":{"amount":1}}`, wantField: "meta"},
		{name: "extra object after a valid one", body: challengeRequest + `{"amount":0.50}`},
		{name: "malformed after a valid key", body: `{"accountId":"a",,"type":"CREDIT"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newServer()

			rec := s.post(tt.body)

			assertStatus(t, rec, http.StatusBadRequest)
			assertContentType(t, rec, "application/problem+json")
			if s.exec.calls != 0 {
				t.Errorf("use case calls = %d, want 0", s.exec.calls)
			}
			p := decodeProblem(t, rec.Body.Bytes())
			if p.Type != "/problems/invalid-request" || p.Title != "Invalid request" || p.Status != 400 ||
				p.Detail != "The request is malformed or contains invalid fields." {
				t.Errorf("problem = %+v", p)
			}
			if len(p.Errors) != 1 {
				t.Fatalf("errors = %+v, want 1", p.Errors)
			}
			fe := p.Errors[0]
			if fe.Code != "INVALID_REQUEST" || fe.Field != tt.wantField || fe.Message == "" {
				t.Errorf("error = %+v, want code INVALID_REQUEST and field %q", fe, tt.wantField)
			}
		})
	}
}

func TestPost_FR01_ErrorMessagesDoNotLeakDecoderInternals(t *testing.T) {
	s := newServer()

	rec := s.post(`{"accountId":"a","type":"CREDIT","amount":"1500.00","currency":"MXN"}`)

	for _, leak := range []string{"json:", "Go value", "domain.", "invalid money amount"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Errorf("body leaks %q: %s", leak, rec.Body)
		}
	}
}

type wireProblem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail"`
	Errors []struct {
		Code    string `json:"code"`
		Field   string `json:"field"`
		Message string `json:"message"`
	} `json:"errors"`
}

func decodeProblem(t *testing.T, b []byte) wireProblem {
	t.Helper()
	var p wireProblem
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatalf("invalid problem: %v\n%s", err, b)
	}
	return p
}

func TestPost_FR01_MapsFormatValidationErrorsTo400(t *testing.T) {
	s := newServer()
	s.exec.err = &domain.ValidationError{Kind: domain.ErrInvalidRequest, Errors: []domain.FieldError{
		{Code: domain.CodeInvalidRequest, Field: "type", Message: "type must be CREDIT or DEBIT"},
		{Code: domain.CodeInvalidRequest, Field: "currency", Message: "currency is required"},
	}}

	rec := s.post(`{"accountId":"a","type":"TRANSFER","amount":2}`)

	assertStatus(t, rec, http.StatusBadRequest)
	assertContentType(t, rec, "application/problem+json")
	assertJSON(t, rec.Body.Bytes(), `{
	  "type": "/problems/invalid-request",
	  "title": "Invalid request",
	  "status": 400,
	  "detail": "The request is malformed or contains invalid fields.",
	  "errors": [
	    {"code": "INVALID_REQUEST", "field": "type", "message": "type must be CREDIT or DEBIT"},
	    {"code": "INVALID_REQUEST", "field": "currency", "message": "currency is required"}
	  ]
	}`)
}

// S-11: every violation is reported, in the shape of spec §8.
func TestPost_FR06_S11_MapsBusinessRuleViolationsTo422WithAllErrors(t *testing.T) {
	s := newServer()
	s.exec.err = fmt.Errorf("wrapped: %w", &domain.ValidationError{Kind: domain.ErrBusinessRule, Errors: []domain.FieldError{
		{Code: "AMOUNT_BELOW_MINIMUM", Field: "amount", Message: "amount must be greater than 1.00"},
		{Code: "UNSUPPORTED_CURRENCY", Field: "currency", Message: "only MXN is supported"},
	}})

	rec := s.post(`{"accountId":"a","type":"CREDIT","amount":0.50,"currency":"USD"}`)

	assertStatus(t, rec, http.StatusUnprocessableEntity)
	assertContentType(t, rec, "application/problem+json")
	assertJSON(t, rec.Body.Bytes(), `{
	  "type": "/problems/business-rule-violation",
	  "title": "Business rule violation",
	  "status": 422,
	  "detail": "The transaction does not satisfy one or more business rules.",
	  "errors": [
	    {"code": "AMOUNT_BELOW_MINIMUM", "field": "amount", "message": "amount must be greater than 1.00"},
	    {"code": "UNSUPPORTED_CURRENCY", "field": "currency", "message": "only MXN is supported"}
	  ]
	}`)
}

// FAILED and UNKNOWN are persisted but answered as problems (spec §6.1, §8)
// that carry the persisted transaction, so the client sees its status.
func TestPost_FR11_MapsProviderErrorsToProblems(t *testing.T) {
	tests := []struct {
		name   string
		tx     func(*testing.T) domain.Transaction
		err    error
		status int
		want   string
	}{
		{
			name:   "P-10 timeout is 504",
			tx:     func(t *testing.T) domain.Transaction { return unknownTx(t, application.FailureCodeProviderTimeout) },
			err:    fmt.Errorf("transaction tx-unknown: %w", application.ErrProviderTimeout),
			status: http.StatusGatewayTimeout,
			want: `{
			  "type": "/problems/provider-timeout",
			  "title": "Provider timeout",
			  "status": 504,
			  "detail": "The provider did not respond in time and may have executed the transaction. Do not retry automatically; it requires reconciliation.",
			  "code": "PROVIDER_TIMEOUT",
			  "transactionId": "tx-unknown",
			  "transaction": {"id": "tx-unknown", "accountId": "acc-123456", "type": "CREDIT", "amount": 1500.00, "currency": "MXN", "description": null, "status": "UNKNOWN", "providerTransactionId": null, "balanceAfter": null, "failureCode": "PROVIDER_TIMEOUT", "failureMessage": "The provider did not respond in time and may have executed the transaction.", "createdAt": "2025-03-15T10:30:00Z"}
			}`,
		},
		{
			name: "P-04 invalid response is 502",
			tx: func(t *testing.T) domain.Transaction {
				return unknownTx(t, application.FailureCodeProviderInvalidResponse)
			},
			err:    fmt.Errorf("transaction tx-unknown: %w", &application.InvalidResponseError{Err: errors.New("bad json")}),
			status: http.StatusBadGateway,
			want: `{
			  "type": "/problems/provider-invalid-response",
			  "title": "Provider returned an invalid response",
			  "status": 502,
			  "detail": "The provider outcome is unknown. Do not retry automatically; the transaction requires reconciliation.",
			  "code": "PROVIDER_INVALID_RESPONSE",
			  "transactionId": "tx-unknown",
			  "transaction": {"id": "tx-unknown", "accountId": "acc-123456", "type": "CREDIT", "amount": 1500.00, "currency": "MXN", "description": null, "status": "UNKNOWN", "providerTransactionId": null, "balanceAfter": null, "failureCode": "PROVIDER_INVALID_RESPONSE", "failureMessage": "The provider did not respond in time and may have executed the transaction.", "createdAt": "2025-03-15T10:30:00Z"}
			}`,
		},
		{
			name:   "P-12 unavailable is 503",
			tx:     failedTx,
			err:    fmt.Errorf("transaction tx-failed: %w", application.ErrProviderUnavailable),
			status: http.StatusServiceUnavailable,
			want: `{
			  "type": "/problems/provider-unavailable",
			  "title": "Provider unavailable",
			  "status": 503,
			  "detail": "The provider could not be reached; the transaction was not executed.",
			  "code": "PROVIDER_UNAVAILABLE",
			  "transactionId": "tx-failed",
			  "transaction": {"id": "tx-failed", "accountId": "acc-123456", "type": "CREDIT", "amount": 1500.00, "currency": "MXN", "description": null, "status": "FAILED", "providerTransactionId": null, "balanceAfter": null, "failureCode": "PROVIDER_UNAVAILABLE", "failureMessage": "The provider could not be reached; the transaction was not executed.", "createdAt": "2025-03-15T10:30:00Z"}
			}`,
		},
		{
			// Defense in depth: an uncertain outcome must never be a 503,
			// which tells the client that retrying is safe.
			name:   "timeout and unavailable together is 504",
			tx:     func(t *testing.T) domain.Transaction { return unknownTx(t, application.FailureCodeProviderTimeout) },
			err:    errors.Join(application.ErrProviderUnavailable, application.ErrProviderTimeout),
			status: http.StatusGatewayTimeout,
		},
		{
			name: "invalid response and unavailable together is 502",
			tx: func(t *testing.T) domain.Transaction {
				return unknownTx(t, application.FailureCodeProviderInvalidResponse)
			},
			err:    errors.Join(application.ErrProviderUnavailable, application.ErrProviderInvalidResponse),
			status: http.StatusBadGateway,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newServer()
			s.exec.tx, s.exec.err = tt.tx(t), tt.err

			rec := s.post(challengeRequest)

			assertStatus(t, rec, tt.status)
			assertContentType(t, rec, "application/problem+json")
			if tt.want != "" {
				assertJSON(t, rec.Body.Bytes(), tt.want)
			}
		})
	}
}

// Spec §6.4: PERSISTENCE_FAILED prevails and its detail depends on the status.
func TestPost_S13_S24_MapsPersistenceFailureTo500WithReconciliationData(t *testing.T) {
	persistErr := fmt.Errorf("%w: transaction x: %w", application.ErrPersistence, errors.New("pq: connection refused"))
	tests := []struct {
		name string
		tx   func(*testing.T) domain.Transaction
		err  error
		want string
	}{
		{
			name: "S-13 EXECUTED",
			tx:   executedTx,
			err:  persistErr,
			want: `{
			  "type": "/problems/persistence-failed",
			  "title": "Transaction could not be recorded",
			  "status": 500,
			  "detail": "The provider confirmed the execution, but the transaction could not be recorded locally. Do not retry it; it will be reconciled using transactionId and providerTransactionId.",
			  "code": "PERSISTENCE_FAILED",
			  "transactionId": "uuid-generado",
			  "transactionStatus": "EXECUTED",
			  "providerTransactionId": "txn-789"
			}`,
		},
		{
			name: "S-24 UNKNOWN",
			tx:   func(t *testing.T) domain.Transaction { return unknownTx(t, application.FailureCodeProviderTimeout) },
			// Even if a provider sentinel were also in the chain, 500 prevails.
			err: errors.Join(persistErr, application.ErrProviderTimeout),
			want: `{
			  "type": "/problems/persistence-failed",
			  "title": "Transaction could not be recorded",
			  "status": 500,
			  "detail": "The transaction could not be recorded locally and the provider may have executed it. Do not retry it automatically; it requires reconciliation using transactionId.",
			  "code": "PERSISTENCE_FAILED",
			  "transactionId": "tx-unknown",
			  "transactionStatus": "UNKNOWN"
			}`,
		},
		{
			name: "REJECTED",
			tx:   rejectedTx,
			err:  persistErr,
			want: `{
			  "type": "/problems/persistence-failed",
			  "title": "Transaction could not be recorded",
			  "status": 500,
			  "detail": "The provider did not execute the transaction, but its result could not be recorded locally.",
			  "code": "PERSISTENCE_FAILED",
			  "transactionId": "tx-rejected",
			  "transactionStatus": "REJECTED"
			}`,
		},
		{
			name: "FAILED",
			tx:   failedTx,
			err:  errors.Join(persistErr, application.ErrProviderUnavailable),
			want: `{
			  "type": "/problems/persistence-failed",
			  "title": "Transaction could not be recorded",
			  "status": 500,
			  "detail": "The provider did not execute the transaction, but its result could not be recorded locally.",
			  "code": "PERSISTENCE_FAILED",
			  "transactionId": "tx-failed",
			  "transactionStatus": "FAILED"
			}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newServer()
			s.exec.tx, s.exec.err = tt.tx(t), tt.err

			rec := s.post(challengeRequest)

			assertStatus(t, rec, http.StatusInternalServerError)
			assertContentType(t, rec, "application/problem+json")
			assertJSON(t, rec.Body.Bytes(), tt.want)
			if strings.Contains(rec.Body.String(), "pq:") {
				t.Errorf("body leaks the database error: %s", rec.Body)
			}
		})
	}
}

func TestPost_UnexpectedErrorIsAGeneric500WithoutInternals(t *testing.T) {
	s := newServer()
	s.exec.err = errors.New(`pq: relation "transactions" does not exist`)

	rec := s.post(challengeRequest)

	assertStatus(t, rec, http.StatusInternalServerError)
	assertContentType(t, rec, "application/problem+json")
	assertJSON(t, rec.Body.Bytes(), `{"type": "/problems/internal-error", "title": "Internal error", "status": 500}`)
}

// P-13: an open breaker is the same 503 as P-12 plus Retry-After in whole
// seconds (rounded up). A plain P-12 has no Retry-After: the client could not
// reach the provider, but we do not know when it will be back.
func TestPost_S06_P13_OpenBreakerIs503WithRetryAfter(t *testing.T) {
	tests := []struct {
		name           string
		err            error
		wantRetryAfter string
	}{
		{"P-13 breaker open", &application.CircuitOpenError{RetryAfter: 30 * time.Second}, "30"},
		{"P-13 rounds up to whole seconds", &application.CircuitOpenError{RetryAfter: 1500 * time.Millisecond}, "2"},
		{"P-13 under a second is 1", &application.CircuitOpenError{RetryAfter: 100 * time.Millisecond}, "1"},
		{"P-12 has no Retry-After", application.ErrProviderUnavailable, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newServer()
			s.exec.tx, s.exec.err = failedTx(t), fmt.Errorf("transaction tx-failed: %w", tt.err)

			rec := s.post(challengeRequest)

			assertStatus(t, rec, http.StatusServiceUnavailable)
			assertContentType(t, rec, "application/problem+json")
			if got := rec.Header().Get("Retry-After"); got != tt.wantRetryAfter {
				t.Errorf("Retry-After = %q, want %q", got, tt.wantRetryAfter)
			}
			assertJSON(t, rec.Body.Bytes(), `{
			  "type": "/problems/provider-unavailable",
			  "title": "Provider unavailable",
			  "status": 503,
			  "detail": "The provider could not be reached; the transaction was not executed.",
			  "code": "PROVIDER_UNAVAILABLE",
			  "transactionId": "tx-failed",
			  "transaction": {"id": "tx-failed", "accountId": "acc-123456", "type": "CREDIT", "amount": 1500.00, "currency": "MXN", "description": null, "status": "FAILED", "providerTransactionId": null, "balanceAfter": null, "failureCode": "PROVIDER_UNAVAILABLE", "failureMessage": "The provider could not be reached; the transaction was not executed.", "createdAt": "2025-03-15T10:30:00Z"}
			}`)
		})
	}
}

// An UNKNOWN must never carry Retry-After: it is not safe to retry.
func TestPost_S06_RetryAfterNeverAccompaniesAnUncertainOutcome(t *testing.T) {
	s := newServer()
	s.exec.tx = unknownTx(t, application.FailureCodeProviderTimeout)
	s.exec.err = errors.Join(&application.CircuitOpenError{RetryAfter: 30 * time.Second}, application.ErrProviderTimeout)

	rec := s.post(challengeRequest)

	assertStatus(t, rec, http.StatusGatewayTimeout)
	if got := rec.Header().Get("Retry-After"); got != "" {
		t.Errorf("Retry-After = %q, want none on a 504", got)
	}
}
