package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

// Pinger checks that a dependency can serve traffic.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Liveness answers GET /healthz without checking dependencies.
func Liveness(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// Readiness answers GET /readyz: 200 if db answers a ping, 503 otherwise.
func Readiness(db Pinger, timeout time.Duration, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		if err := db.Ping(ctx); err != nil {
			logger.Warn("readiness check failed", "error", err)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
}
