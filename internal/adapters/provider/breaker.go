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

// Fixed thresholds; only the ratio and open timeout are configurable.
const (
	breakerConsecutiveFailures = 5
	breakerMinRequests         = 20 // so 1 failure out of 2 does not trip it
	breakerInterval            = 60 * time.Second
	breakerHalfOpenProbes      = 3
)

// errProviderFailure only feeds gobreaker's counts; callers get the real answer.
var errProviderFailure = errors.New("provider failure")

type exchanger interface {
	exchange(ctx context.Context, req application.ProviderRequest) (application.ProviderResult, int, error)
}

// BreakerConfig configures the Breaker.
type BreakerConfig struct {
	FailureRatio float64       // in (0, 1]
	OpenTimeout  time.Duration // also the Retry-After
	Logger       *slog.Logger  // nil discards
}

// Breaker wraps the Client in a circuit breaker. While open it returns an
// *application.CircuitOpenError without calling the provider (FAILED).
type Breaker struct {
	next       exchanger
	cb         *gobreaker.CircuitBreaker[call]
	retryAfter time.Duration
}

type call struct {
	res application.ProviderResult
	err error
}

// NewBreaker wraps client in a circuit breaker.
func NewBreaker(client *Client, cfg BreakerConfig) (*Breaker, error) {
	return newBreaker(client, cfg)
}

func newBreaker(next exchanger, cfg BreakerConfig) (*Breaker, error) {
	// Positive check so NaN is rejected too.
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
	}
	return &Breaker{
		next:       next,
		cb:         gobreaker.NewCircuitBreaker[call](settings),
		retryAfter: cfg.OpenTimeout,
	}, nil
}

// Execute runs the whole client call (retry included) inside the breaker.
func (b *Breaker) Execute(ctx context.Context, req application.ProviderRequest) (application.ProviderResult, error) {
	out, err := b.cb.Execute(func() (call, error) {
		res, status, err := b.next.exchange(ctx, req)
		c := call{res: res, err: err}
		if countsAsFailure(status, err) {
			return c, errProviderFailure
		}
		return c, nil
	})
	if errors.Is(err, gobreaker.ErrOpenState) || errors.Is(err, gobreaker.ErrTooManyRequests) {
		return application.ProviderResult{}, &application.CircuitOpenError{RetryAfter: b.retryAfter}
	}
	return out.res, out.err
}

// countsAsFailure is the "breaker" column of spec §6.3: it decides by HTTP
// status, so any 4xx is a healthy provider and any 5xx a sick one.
func countsAsFailure(status int, err error) bool {
	switch {
	case isClientError(status):
		return false
	case isSuccess(status):
		return err != nil
	default:
		return true
	}
}
