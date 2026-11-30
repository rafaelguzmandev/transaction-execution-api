package main

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/adapters/provider"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
)

const (
	// maxProviderRetries caps PROVIDER_MAX_RETRIES (plan §10): one retry of
	// the connection is enough, and every extra one stretches the budget.
	maxProviderRetries = 1

	// responseMargin is kept in the budget for encoding and writing the
	// response and for timer slack once the persistence deadline ends.
	responseMargin = 500 * time.Millisecond
)

// config holds every setting of the service, read from the environment
// variables of plan §10.
type config struct {
	HTTPAddr           string
	DatabaseURL        string
	DBMaxConns         int32
	MigrateOnStart     bool
	ProviderBaseURL    string
	ProviderTimeout    time.Duration
	ProviderMaxRetries int
	// BreakerFailureRatio and BreakerOpenTimeout tune the circuit breaker
	// (T17); its other thresholds are fixed in the provider package.
	BreakerFailureRatio float64
	BreakerOpenTimeout  time.Duration
	ShutdownTimeout     time.Duration
	LogLevel            slog.Level
}

// loadConfig reads the configuration through getenv (os.Getenv in main) and
// reports every invalid variable at once. Messages name the variable but
// never echo DATABASE_URL, which carries the password.
func loadConfig(getenv func(string) string) (config, error) {
	r := envReader{getenv: getenv}
	cfg := config{
		HTTPAddr:            r.str("HTTP_ADDR", ":8080"),
		DatabaseURL:         r.required("DATABASE_URL"),
		DBMaxConns:          r.int32("DB_MAX_CONNS", 20, 1),
		MigrateOnStart:      r.bool("MIGRATE_ON_START", true),
		ProviderBaseURL:     r.required("PROVIDER_BASE_URL"),
		ProviderTimeout:     r.duration("PROVIDER_TIMEOUT", 3*time.Second),
		ProviderMaxRetries:  r.int("PROVIDER_MAX_RETRIES", 1, 0, maxProviderRetries),
		BreakerFailureRatio: r.ratio("BREAKER_FAILURE_RATIO", 0.5),
		BreakerOpenTimeout:  r.duration("BREAKER_OPEN_TIMEOUT", 30*time.Second),
		ShutdownTimeout:     r.duration("SHUTDOWN_TIMEOUT", 20*time.Second),
		LogLevel:            r.logLevel("LOG_LEVEL", slog.LevelInfo),
	}
	if len(r.errs) == 0 {
		// Only on parsed values: a rejected one was replaced by its default.
		r.errs = checkTimeBudget(cfg, serverLimits{read: readTimeout, write: writeTimeout})
	}
	if err := errors.Join(r.errs...); err != nil {
		return config{}, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, nil
}

// serverLimits are the http.Server timeouts the budget depends on.
type serverLimits struct {
	read  time.Duration // ReadTimeout: from the first byte to the end of the body
	write time.Duration // WriteTimeout: from the end of the headers
}

// checkTimeBudget enforces plan §8 (H-02). The handler reads the whole body
// before calling the provider, and net/http starts WriteTimeout when the
// headers are read but ends the body read at ReadTimeout from the first
// byte, so a POST may need, after its headers:
//
//	ReadTimeout + provider.WorstCase + SaveDeadline + responseMargin
//
// That must fit in WriteTimeout, or the outcome is persisted but the client
// never gets it. SHUTDOWN_TIMEOUT must exceed WriteTimeout so that a
// handler in flight when SIGTERM arrives finishes before the pool closes
// (S-25). The handlers' contexts are detached, so these bounds are not cut
// short by a client that leaves.
func checkTimeBudget(cfg config, limits serverLimits) []error {
	var errs []error
	if cfg.ProviderTimeout <= provider.DialTimeout {
		// Otherwise the attempt deadline cuts the dial and an unreachable
		// provider is no longer told apart from a slow one.
		errs = append(errs, fmt.Errorf("PROVIDER_TIMEOUT: must be greater than the %s connection timeout, got %s",
			provider.DialTimeout, cfg.ProviderTimeout))
	}
	providerWorst := provider.WorstCase(cfg.ProviderTimeout, cfg.ProviderMaxRetries)
	if total := limits.read + providerWorst + application.SaveDeadline + responseMargin; total >= limits.write {
		errs = append(errs, fmt.Errorf(
			"PROVIDER_TIMEOUT, PROVIDER_MAX_RETRIES: a request may take %s (body %s + provider %s + persistence %s + response %s), not below the server WriteTimeout %s",
			total, limits.read, providerWorst, application.SaveDeadline, responseMargin, limits.write))
	}
	if cfg.ShutdownTimeout <= limits.write {
		errs = append(errs, fmt.Errorf("SHUTDOWN_TIMEOUT: must be greater than the server WriteTimeout %s, got %s",
			limits.write, cfg.ShutdownTimeout))
	}
	return errs
}

// envReader parses variables and collects the errors instead of stopping
// at the first one. An unset or blank variable takes its default.
type envReader struct {
	getenv func(string) string
	errs   []error
}

func (r *envReader) lookup(key string) (string, bool) {
	v := strings.TrimSpace(r.getenv(key))
	return v, v != ""
}

func (r *envReader) fail(key, format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf("%s: "+format, append([]any{key}, args...)...))
}

func (r *envReader) str(key, def string) string {
	if v, ok := r.lookup(key); ok {
		return v
	}
	return def
}

func (r *envReader) required(key string) string {
	v, ok := r.lookup(key)
	if !ok {
		r.fail(key, "is required")
	}
	return v
}

func (r *envReader) int(key string, def, minimum, maximum int) int {
	raw, ok := r.lookup(key)
	if !ok {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < minimum || n > maximum {
		r.fail(key, "must be an integer between %d and %d, got %q", minimum, maximum, raw)
		return def
	}
	return n
}

// int32 exists because pgxpool sizes the pool with an int32; parsing with
// bitSize 32 rejects anything that does not fit.
func (r *envReader) int32(key string, def, minimum int32) int32 {
	raw, ok := r.lookup(key)
	if !ok {
		return def
	}
	n, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || n < int64(minimum) {
		r.fail(key, "must be an integer between %d and %d, got %q", minimum, math.MaxInt32, raw)
		return def
	}
	return int32(n)
}

// ratio reads a fraction in (0, 1]. The positive range check also rejects
// NaN, which ParseFloat accepts.
func (r *envReader) ratio(key string, def float64) float64 {
	raw, ok := r.lookup(key)
	if !ok {
		return def
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || !(f > 0 && f <= 1) {
		r.fail(key, "must be a number in (0, 1], got %q", raw)
		return def
	}
	return f
}

func (r *envReader) bool(key string, def bool) bool {
	raw, ok := r.lookup(key)
	if !ok {
		return def
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		r.fail(key, "must be true or false, got %q", raw)
		return def
	}
	return b
}

// duration accepts Go durations ("3s", "1500ms"); a bare number has no unit
// and is rejected. It must be positive.
func (r *envReader) duration(key string, def time.Duration) time.Duration {
	raw, ok := r.lookup(key)
	if !ok {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		r.fail(key, "must be a positive duration such as 3s, got %q", raw)
		return def
	}
	return d
}

func (r *envReader) logLevel(key string, def slog.Level) slog.Level {
	raw, ok := r.lookup(key)
	if !ok {
		return def
	}
	switch strings.ToLower(raw) {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		r.fail(key, "must be debug, info, warn or error, got %q", raw)
		return def
	}
}
