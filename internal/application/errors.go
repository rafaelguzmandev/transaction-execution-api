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
	// retries, or the circuit breaker was open. → FAILED, 503.
	ErrProviderUnavailable = errors.New("provider unavailable")

	// ErrProviderTimeout means the connection was established but no answer
	// arrived in time, so the provider may have executed it. → UNKNOWN, 504.
	ErrProviderTimeout = errors.New("provider timeout")

	// ErrProviderInvalidResponse means the provider answered something that
	// is not a valid approval or rejection, or the connection broke after
	// sending. → UNKNOWN, 502.
	ErrProviderInvalidResponse = errors.New("provider invalid response")
)

// CircuitOpenError is an ErrProviderUnavailable returned without calling the
// provider because the circuit breaker is open, or half-open with all its
// probes in flight. The request surely never left → FAILED, 503.
type CircuitOpenError struct {
	// RetryAfter is how long the client should wait before retrying; the
	// handler sends it as the Retry-After header.
	RetryAfter time.Duration
}

func (e *CircuitOpenError) Error() string {
	return ErrProviderUnavailable.Error() + ": circuit breaker is open"
}

// Unwrap makes errors.Is(err, ErrProviderUnavailable) true, so the use case
// stores it as FAILED exactly like a connection that could not be opened.
func (e *CircuitOpenError) Unwrap() error { return ErrProviderUnavailable }

// ErrPersistence means the transaction could not be saved after its retries
// (spec §6.4). It prevails over any provider error. → 500.
var ErrPersistence = errors.New("persistence failed")

// PersistenceError is the ErrPersistence returned by Execute. It keeps what
// is needed to reconcile the unsaved outcome from the log, next to the
// transaction Execute returns with it. OutcomeErr is
// deliberately not unwrapped, so errors.Is never matches a provider sentinel
// and PERSISTENCE_FAILED always prevails.
type PersistenceError struct {
	// TransactionID is our id of the unsaved transaction.
	TransactionID string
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

// ErrQueryTimeout means a GET /transactions query did not finish within
// ListTimeout and was cancelled. Retrying is safe: nothing changed.
// → 503.
var ErrQueryTimeout = errors.New("query timeout")
