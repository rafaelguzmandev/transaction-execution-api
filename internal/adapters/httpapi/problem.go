package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

const problemContentType = "application/problem+json"

const codeQueryTimeout = "QUERY_TIMEOUT"

// problem is an RFC 9457 problem detail with the extensions of spec §8.
type problem struct {
	Type                  string       `json:"type"`
	Title                 string       `json:"title"`
	Status                int          `json:"status"`
	Detail                string       `json:"detail,omitempty"`
	Code                  string       `json:"code,omitempty"`
	TransactionID         string       `json:"transactionId,omitempty"`
	TransactionStatus     string       `json:"transactionStatus,omitempty"`
	ProviderTransactionID string       `json:"providerTransactionId,omitempty"`
	Errors                []fieldError `json:"errors,omitempty"`
	// Transaction is the persisted FAILED or UNKNOWN transaction.
	Transaction *transactionResponse `json:"transaction,omitempty"`

	retryAfter time.Duration // Retry-After header, not body
}

type fieldError struct {
	Code    string `json:"code"`
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

var internalProblemBody = []byte(`{"type":"/problems/internal-error","title":"Internal error","status":500}`)

// persistenceDetail is the PERSISTENCE_FAILED detail (spec §6.4).
const persistenceDetail = "The transaction could not be recorded locally. Do not retry it automatically; it requires reconciliation using transactionId."

// problemFor is the only place where errors become HTTP statuses. Order
// matters: persistence first, then uncertain errors before unavailable.
func problemFor(err error, tx domain.Transaction) (problem, bool) {
	var verr *domain.ValidationError
	switch {
	case errors.As(err, &verr):
		return validationProblem(verr), true
	case errors.Is(err, application.ErrPersistence):
		return persistenceProblem(tx), true
	case errors.Is(err, application.ErrProviderTimeout):
		return problem{
			Type: "/problems/provider-timeout", Title: "Provider timeout", Status: http.StatusGatewayTimeout,
			Detail: "The provider did not respond in time and may have executed the transaction. Do not retry automatically; it requires reconciliation.",
			Code:   application.FailureCodeProviderTimeout, TransactionID: tx.ID(),
			Transaction: persistedTransaction(tx),
		}, true
	case errors.Is(err, application.ErrProviderInvalidResponse):
		return problem{
			Type: "/problems/provider-invalid-response", Title: "Provider returned an invalid response", Status: http.StatusBadGateway,
			Detail: "The provider outcome is unknown. Do not retry automatically; the transaction requires reconciliation.",
			Code:   application.FailureCodeProviderInvalidResponse, TransactionID: tx.ID(),
			Transaction: persistedTransaction(tx),
		}, true
	case errors.Is(err, application.ErrProviderUnavailable):
		p := problem{
			Type: "/problems/provider-unavailable", Title: "Provider unavailable", Status: http.StatusServiceUnavailable,
			Detail: "The provider could not be reached; the transaction was not executed.",
			Code:   application.FailureCodeProviderUnavailable, TransactionID: tx.ID(),
			Transaction: persistedTransaction(tx),
		}
		var open *application.CircuitOpenError
		if errors.As(err, &open) {
			p.retryAfter = open.RetryAfter
		}
		return p, true
	case errors.Is(err, application.ErrQueryTimeout):
		return problem{
			Type: "/problems/query-timeout", Title: "Query timeout", Status: http.StatusServiceUnavailable,
			Detail: "The query did not complete in time. It is safe to retry; narrowing the filters or the page depth makes it cheaper.",
			Code:   codeQueryTimeout,
		}, true
	default:
		return problem{}, false
	}
}

func persistedTransaction(tx domain.Transaction) *transactionResponse {
	if !tx.IsResolved() {
		return nil
	}
	res := newTransactionResponse(tx)
	return &res
}

func validationProblem(verr *domain.ValidationError) problem {
	p := problem{
		Type: "/problems/invalid-request", Title: "Invalid request", Status: http.StatusBadRequest,
		Detail: "The request is malformed or contains invalid fields.",
	}
	if errors.Is(verr, domain.ErrBusinessRule) {
		p = problem{
			Type: "/problems/business-rule-violation", Title: "Business rule violation", Status: http.StatusUnprocessableEntity,
			Detail: "The transaction does not satisfy one or more business rules.",
		}
	}
	for _, fe := range verr.Errors {
		p.Errors = append(p.Errors, fieldError(fe))
	}
	return p
}

func persistenceProblem(tx domain.Transaction) problem {
	return problem{
		Type: "/problems/persistence-failed", Title: "Transaction could not be recorded", Status: http.StatusInternalServerError,
		Detail: persistenceDetail, Code: "PERSISTENCE_FAILED",
		TransactionID: tx.ID(), TransactionStatus: string(tx.Status()),
		ProviderTransactionID: tx.ProviderTransactionID(),
	}
}

// writeError writes err as problem+json; unknown errors become a generic 500.
func (h *handler) writeError(w http.ResponseWriter, r *http.Request, err error, tx domain.Transaction) {
	logger := h.loggerFor(r.Context())
	p, ok := problemFor(err, tx)
	if !ok {
		logger.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		writeInternalError(w, logger)
		return
	}
	if p.retryAfter > 0 {
		w.Header().Set("Retry-After", retryAfterSeconds(p.retryAfter))
	}
	writeBody(w, logger, p.Status, problemContentType, p)
}

// retryAfterSeconds rounds up so the client never retries too early.
func retryAfterSeconds(d time.Duration) string {
	return strconv.FormatInt(int64((d+time.Second-1)/time.Second), 10)
}

func writeInternalError(w http.ResponseWriter, logger *slog.Logger) {
	w.Header().Set("Content-Type", problemContentType)
	w.WriteHeader(http.StatusInternalServerError)
	if _, err := w.Write(internalProblemBody); err != nil {
		logger.Debug("write response", "error", err)
	}
}

// logOutcome logs a resolved transaction; never description nor bodies.
func (h *handler) logOutcome(ctx context.Context, tx domain.Transaction, err error) {
	logger := h.loggerFor(ctx)

	if errors.Is(err, application.ErrPersistence) {
		logger.Error("transaction could not be recorded",
			"transaction_id", tx.ID(),
			"account_id", tx.AccountID(),
			"transaction_status", string(tx.Status()),
			"provider_transaction_id", tx.ProviderTransactionID(),
			"error", err)
		return
	}

	attrs := []any{"transaction_id", tx.ID(), "status", string(tx.Status())}
	if id := tx.ProviderTransactionID(); id != "" {
		attrs = append(attrs, "provider_transaction_id", id)
	}
	level := slog.LevelInfo
	if err != nil {
		level = slog.LevelWarn
		attrs = append(attrs, "error", err)
	}
	logger.Log(ctx, level, "transaction processed", attrs...)
}
