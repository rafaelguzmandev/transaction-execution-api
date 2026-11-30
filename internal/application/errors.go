package application

import (
	"errors"
	"time"
)

// Technical provider errors (spec §6.3). A rejection confirmed by the provider
// is not one of them: it arrives as a ProviderResult with OutcomeRejected.
// Each sentinel decides the status the transaction is stored with.
var (
	// ErrProviderUnavailable means the request surely never reached the
	// provider: the connection could not be established after the safe
	// retries, or the circuit breaker was open (P-12, P-13). → FAILED, 503.
	ErrProviderUnavailable = errors.New("provider unavailable")

	// ErrProviderTimeout means the connection was established but no answer
	// arrived in time, so the provider may have executed it (P-10). → UNKNOWN, 504.
	ErrProviderTimeout = errors.New("provider timeout")

	// ErrProviderInvalidResponse means the provider answered something that
	// is not a valid approval or rejection, or the connection broke after
	// sending (P-02…P-04, P-07…P-09, P-11). → UNKNOWN, 502.
	ErrProviderInvalidResponse = errors.New("provider invalid response")
)

// CircuitOpenError is an ErrProviderUnavailable returned without calling the
// provider because the circuit breaker is open, or half-open with all its
// probes in flight (P-13). The request surely never left → FAILED, 503.
type CircuitOpenError struct {
	// RetryAfter is how long the client should wait before retrying; the
	// handler sends it as the Retry-After header.
	RetryAfter time.Duration
}

func (e *CircuitOpenError) Error() string {
	return ErrProviderUnavailable.Error() + ": circuit breaker is open"
}

// Unwrap makes errors.Is(err, ErrProviderUnavailable) true, so the use case
// stores it as FAILED exactly like P-12.
func (e *CircuitOpenError) Unwrap() error { return ErrProviderUnavailable }

// ErrPersistence means the transaction could not be saved after its retries
// (spec §6.4, ADR-0005). It prevails over any provider error. → 500.
var ErrPersistence = errors.New("persistence failed")

// PersistenceError is the ErrPersistence returned by Execute. Besides the
// cause it keeps what is needed to reconcile the unsaved outcome by hand
// (M-03): the provider id, even when only an invalid response carried it
// (P-02), and the provider error that resolved the transaction.
//
// OutcomeErr is kept as a field and deliberately not unwrapped: errors.Is on
// a PersistenceError matches ErrPersistence and the cause only, never a
// provider sentinel, so PERSISTENCE_FAILED prevails wherever it is mapped.
// errors.Join would expose both and make that depend on the mapping order.
type PersistenceError struct {
	// TransactionID is our id of the unsaved transaction.
	TransactionID string
	// ProviderTransactionID is the provider's id if it was known: from the
	// EXECUTED transaction or from an invalid response (P-02); else "".
	ProviderTransactionID string
	// OutcomeErr is the provider error behind a FAILED or UNKNOWN outcome;
	// nil for EXECUTED and REJECTED. For logs only.
	OutcomeErr error
	// Err is the cause of the last failed save.
	Err error
}

func (e *PersistenceError) Error() string {
	msg := ErrPersistence.Error() + ": transaction " + e.TransactionID + ": " + e.Err.Error()
	if e.OutcomeErr != nil {
		msg += " (provider outcome: " + e.OutcomeErr.Error() + ")"
	}
	return msg
}

// Unwrap exposes ErrPersistence and the save cause, never OutcomeErr.
func (e *PersistenceError) Unwrap() []error { return []error{ErrPersistence, e.Err} }

// InvalidResponseError is an ErrProviderInvalidResponse that keeps the
// provider's transaction id when it could be read (P-02), only so it can be
// logged for reconciliation; it never turns the transaction into EXECUTED.
type InvalidResponseError struct {
	// ProviderTransactionID is the provider's id, or "" if it was not readable.
	ProviderTransactionID string
	// Err is the underlying cause (decode error, contradiction...); may be nil.
	Err error
}

func (e *InvalidResponseError) Error() string {
	if e.Err == nil {
		return ErrProviderInvalidResponse.Error()
	}
	return ErrProviderInvalidResponse.Error() + ": " + e.Err.Error()
}

// Unwrap lets errors.Is match both ErrProviderInvalidResponse and the cause.
func (e *InvalidResponseError) Unwrap() []error {
	if e.Err == nil {
		return []error{ErrProviderInvalidResponse}
	}
	return []error{ErrProviderInvalidResponse, e.Err}
}

// ErrQueryTimeout means a GET /transactions query did not finish within
// ListTimeout and was cancelled (H-01). Retrying is safe: nothing changed.
// → 503.
var ErrQueryTimeout = errors.New("query timeout")
