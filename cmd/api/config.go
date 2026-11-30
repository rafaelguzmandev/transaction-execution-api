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
)

// The provider settings are bounded so a POST always fits in WriteTimeout
// (TestTimeBudget_H02_LargestSettingsFitWriteTimeout checks the sum).
const (
	maxProviderRetries = 1
	maxProviderTimeout = 3 * time.Second
)

// config holds every setting read from the environment (see .env.example).
type config struct {
	HTTPAddr           string
	DatabaseURL        string
	DBMaxConns         int32
	MigrateOnStart     bool
	ProviderBaseURL    string
	ProviderTimeout    time.Duration
	ProviderMaxRetries int
	BreakerOpenTimeout time.Duration
	ShutdownTimeout    time.Duration
	LogLevel           slog.Level
}

// loadConfig reports every invalid variable at once and never echoes
// DATABASE_URL, which carries the password.
func loadConfig(getenv func(string) string) (config, error) {
	r := envReader{getenv: getenv}
	cfg := config{
		HTTPAddr:        r.str("HTTP_ADDR", ":8080"),
		DatabaseURL:     r.required("DATABASE_URL"),
		DBMaxConns:      r.int32("DB_MAX_CONNS", 20, 1),
		MigrateOnStart:  r.bool("MIGRATE_ON_START", true),
		ProviderBaseURL: r.required("PROVIDER_BASE_URL"),
		// Above the dial timeout, so an unreachable provider is a dial error.
		ProviderTimeout:    r.duration("PROVIDER_TIMEOUT", 3*time.Second, provider.DialTimeout, maxProviderTimeout),
		ProviderMaxRetries: r.int("PROVIDER_MAX_RETRIES", 1, 0, maxProviderRetries),
		BreakerOpenTimeout: r.duration("BREAKER_OPEN_TIMEOUT", 30*time.Second, 0, 0),
		// Longer than WriteTimeout, so shutdown waits for any in-flight POST.
		ShutdownTimeout: r.duration("SHUTDOWN_TIMEOUT", 20*time.Second, writeTimeout, 0),
		LogLevel:        r.logLevel("LOG_LEVEL", slog.LevelInfo),
	}
	if err := errors.Join(r.errs...); err != nil {
		return config{}, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, nil
}

// envReader collects every error; an unset or blank variable takes its default.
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

// duration reads a duration d with above < d, and d <= atMost unless atMost is 0.
func (r *envReader) duration(key string, def, above, atMost time.Duration) time.Duration {
	raw, ok := r.lookup(key)
	if !ok {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= above || (atMost > 0 && d > atMost) {
		bounds := "greater than " + above.String()
		if atMost > 0 {
			bounds += " and at most " + atMost.String()
		}
		r.fail(key, "must be a duration such as 3s, %s, got %q", bounds, raw)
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
