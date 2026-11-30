package provider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/sony/gobreaker/v2"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
)

// Fixed breaker thresholds. Only the failure ratio and the open timeout
// are configurable (BREAKER_FAILURE_RATIO, BREAKER_OPEN_TIMEOUT).
const (
	// breakerConsecutiveFailures opens the breaker on its own, however few
	// requests there were.
	breakerConsecutiveFailures = 5
	// breakerMinRequests keeps the ratio rule from opening on a handful of
	// requests: 1 failure out of 2 is not a sick provider.
	breakerMinRequests = 20
	// breakerInterval is gobreaker's fixed window: closed-state counts are
	// cleared every 60 s.
	breakerInterval = 60 * time.Second
	// breakerHalfOpenProbes is how many requests may test a recovering
	// provider; all of them must succeed to close the breaker.
	breakerHalfOpenProbes = 3
	// halfOpenRetryAfter is the Retry-After while the half-open probes are
	// in flight: they end within one provider call, so the open timeout
	// would overstate the wait.
	halfOpenRetryAfter = time.Second
)

// errProviderFailure tells gobreaker that a call counts as a provider
// failure. It never leaves the Breaker: callers get the real answer.
var errProviderFailure = errors.New("provider failure")

// exchanger is what the Breaker wraps: the client's full call, safe retry
// included, plus the HTTP status of the answer. *Client implements it.
type exchanger interface {
	exchange(ctx context.Context, req application.ProviderRequest) (application.ProviderResult, int, error)
}

// BreakerConfig configures the Breaker.
type BreakerConfig struct {
	// FailureRatio opens the breaker once at least 20 requests in the window
	// failed at this ratio or more (BREAKER_FAILURE_RATIO), in (0, 1].
	FailureRatio float64
	// OpenTimeout is how long the breaker stays open before probing the
	// provider again (BREAKER_OPEN_TIMEOUT). It is also the Retry-After.
	OpenTimeout time.Duration
	// Logger receives the state changes. Nil discards them.
	Logger *slog.Logger
}

// Breaker is an application.ProviderGateway that wraps the Client in a
// circuit breaker (gobreaker). While it is open, or half-open with its probes
// in flight, it returns an *application.CircuitOpenError without calling the
// provider (P-13): FAILED is certain because nothing was sent.
type Breaker struct {
	next       exchanger
	cb         *gobreaker.CircuitBreaker[call]
	retryAfter time.Duration
}

// call is the real answer carried through gobreaker, which only sees the
// error used to count health.
type call struct {
	res application.ProviderResult
	err error
}

// NewBreaker wraps client in a circuit breaker configured with cfg and the
// fixed thresholds above.
func NewBreaker(client *Client, cfg BreakerConfig) (*Breaker, error) {
	return newBreaker(client, cfg)
}

func newBreaker(next exchanger, cfg BreakerConfig) (*Breaker, error) {
	// Written as a positive range check so NaN, which fails every
	// comparison, is rejected too.
	if !(cfg.FailureRatio > 0 && cfg.FailureRatio <= 1) {
		return nil, fmt.Errorf("breaker failure ratio must be in (0, 1], got %v", cfg.FailureRatio)
	}
	if cfg.OpenTimeout <= 0 {
		return nil, errors.New("breaker open timeout must be positive")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	settings := gobreaker.Settings{
		Name:        "provider",
		MaxRequests: breakerHalfOpenProbes,
		Interval:    breakerInterval,
		Timeout:     cfg.OpenTimeout,
		ReadyToTrip: func(c gobreaker.Counts) bool {
			return c.ConsecutiveFailures >= breakerConsecutiveFailures ||
				(c.Requests >= breakerMinRequests &&
					float64(c.TotalFailures) >= cfg.FailureRatio*float64(c.Requests))
		},
		OnStateChange: func(name string, from, to gobreaker.State) {
			logger.Warn("circuit breaker state changed",
				slog.String("breaker", name), slog.String("from", from.String()), slog.String("to", to.String()))
		},
		// The default (only a nil error is a success) is exactly what we
		// need, because the closure below returns errProviderFailure only
		// for answers that count as failures.
	}
	return &Breaker{
		next:       next,
		cb:         gobreaker.NewCircuitBreaker[call](settings),
		retryAfter: cfg.OpenTimeout,
	}, nil
}

// Execute runs the client's whole call, connection retry included, inside the
// breaker, so each transaction counts as one success or one failure.
func (b *Breaker) Execute(ctx context.Context, req application.ProviderRequest) (application.ProviderResult, error) {
	out, err := b.cb.Execute(func() (call, error) {
		res, status, err := b.next.exchange(ctx, req)
		c := call{res: res, err: err}
		if countsAsFailure(status, err) {
			return c, errProviderFailure
		}
		return c, nil
	})
	switch {
	case errors.Is(err, gobreaker.ErrOpenState):
		return application.ProviderResult{}, &application.CircuitOpenError{RetryAfter: b.retryAfter}
	case errors.Is(err, gobreaker.ErrTooManyRequests):
		return application.ProviderResult{}, &application.CircuitOpenError{RetryAfter: halfOpenRetryAfter}
	}
	return out.res, out.err
}

// countsAsFailure is the "breaker" column of spec §6.3. It decides by the HTTP
// status, not by the error: a 5xx REJECTED is a valid answer (P-06) from a
// sick provider, while an unreadable 4xx (P-08) comes from a healthy one.
// status is that of a complete answer, or 0 when none was read.
func countsAsFailure(status int, err error) bool {
	switch {
	case isClientError(status):
		// P-05, P-07, P-08: the provider is up and deciding ("insufficient
		// funds" is a healthy provider).
		return false
	case isSuccess(status):
		// P-01 is a success; P-02…P-04 are invalid answers.
		return err != nil
	default:
		// 5xx (P-06…P-08), 1xx/3xx (P-09) and no answer (P-10…P-12).
		return true
	}
}
