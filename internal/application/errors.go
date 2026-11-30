package application

import (
	"errors"
	"time"
)

// Technical provider errors (spec §6.3). A rejection is not an error.
var (
	// ErrProviderUnavailable: the request surely never left. → FAILED, 503.
	ErrProviderUnavailable = errors.New("provider unavailable")
	// ErrProviderTimeout: connected but no answer in time. → UNKNOWN, 504.
	ErrProviderTimeout = errors.New("provider timeout")
	// ErrProviderInvalidResponse: unusable answer or broken connection. → UNKNOWN, 502.
	ErrProviderInvalidResponse = errors.New("provider invalid response")
)

// CircuitOpenError is an ErrProviderUnavailable from an open breaker.
type CircuitOpenError struct {
	RetryAfter time.Duration
}

func (e *CircuitOpenError) Error() string {
	return ErrProviderUnavailable.Error() + ": circuit breaker is open"
}

// Unwrap returns ErrProviderUnavailable.
func (e *CircuitOpenError) Unwrap() error { return ErrProviderUnavailable }

// ErrPersistence means the outcome could not be saved (spec §6.4). → 500.
var ErrPersistence = errors.New("persistence failed")

// PersistenceError is the ErrPersistence returned by Execute. OutcomeErr is
// for logs only and not unwrapped, so PERSISTENCE_FAILED always prevails.
type PersistenceError struct {
	TransactionID string
	OutcomeErr    error
	Err           error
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

// ErrQueryTimeout means a GET /transactions query exceeded ListTimeout. → 503.
var ErrQueryTimeout = errors.New("query timeout")
