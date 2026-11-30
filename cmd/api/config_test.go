package main

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/adapters/provider"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
)

// env builds a getenv function over a map; missing keys read as "".
func env(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

// requiredOnly sets just the variables without a default.
func requiredOnly() map[string]string {
	return map[string]string{
		"DATABASE_URL":      "postgres://localhost:5433/transactions?sslmode=disable",
		"PROVIDER_BASE_URL": "http://localhost:8081",
	}
}

func TestLoadConfig_AppliesPlanDefaults(t *testing.T) {
	cfg, err := loadConfig(env(requiredOnly()))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	want := config{
		HTTPAddr:            ":8080",
		DatabaseURL:         "postgres://localhost:5433/transactions?sslmode=disable",
		DBMaxConns:          20,
		MigrateOnStart:      true,
		ProviderBaseURL:     "http://localhost:8081",
		ProviderTimeout:     3 * time.Second,
		ProviderMaxRetries:  1,
		BreakerFailureRatio: 0.5,
		BreakerOpenTimeout:  30 * time.Second,
		ShutdownTimeout:     20 * time.Second,
		LogLevel:            slog.LevelInfo,
	}
	if cfg != want {
		t.Errorf("config =\n%+v\nwant\n%+v", cfg, want)
	}
}

func TestLoadConfig_ReadsEveryVariable(t *testing.T) {
	vars := map[string]string{
		"HTTP_ADDR":             "127.0.0.1:9090",
		"DATABASE_URL":          "postgres://db:5432/x",
		"DB_MAX_CONNS":          "5",
		"MIGRATE_ON_START":      "false",
		"PROVIDER_BASE_URL":     "http://wiremock:8080",
		"PROVIDER_TIMEOUT":      "1500ms",
		"PROVIDER_MAX_RETRIES":  "0",
		"BREAKER_FAILURE_RATIO": "0.75",
		"BREAKER_OPEN_TIMEOUT":  "45s",
		"SHUTDOWN_TIMEOUT":      "30s",
		"LOG_LEVEL":             "DEBUG",
	}
	cfg, err := loadConfig(env(vars))
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	want := config{
		HTTPAddr:            "127.0.0.1:9090",
		DatabaseURL:         "postgres://db:5432/x",
		DBMaxConns:          5,
		MigrateOnStart:      false,
		ProviderBaseURL:     "http://wiremock:8080",
		ProviderTimeout:     1500 * time.Millisecond,
		ProviderMaxRetries:  0,
		BreakerFailureRatio: 0.75,
		BreakerOpenTimeout:  45 * time.Second,
		ShutdownTimeout:     30 * time.Second,
		LogLevel:            slog.LevelDebug,
	}
	if cfg != want {
		t.Errorf("config =\n%+v\nwant\n%+v", cfg, want)
	}
}

func TestLoadConfig_LogLevels(t *testing.T) {
	tests := map[string]slog.Level{
		"debug": slog.LevelDebug,
		"info":  slog.LevelInfo,
		"warn":  slog.LevelWarn,
		"error": slog.LevelError,
		"Warn":  slog.LevelWarn,
	}
	for raw, want := range tests {
		t.Run(raw, func(t *testing.T) {
			vars := requiredOnly()
			vars["LOG_LEVEL"] = raw
			cfg, err := loadConfig(env(vars))
			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			if cfg.LogLevel != want {
				t.Errorf("LogLevel = %v, want %v", cfg.LogLevel, want)
			}
		})
	}
}

// Every invalid variable is reported at once, so a broken deployment is
// fixed in one round trip; each message names the variable.
func TestLoadConfig_RejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name string
		vars map[string]string
		want []string
	}{
		{
			name: "required variables missing",
			vars: map[string]string{},
			want: []string{"DATABASE_URL", "PROVIDER_BASE_URL"},
		},
		{
			name: "required variables blank",
			vars: map[string]string{"DATABASE_URL": "  ", "PROVIDER_BASE_URL": ""},
			want: []string{"DATABASE_URL", "PROVIDER_BASE_URL"},
		},
		{
			name: "every optional variable malformed",
			vars: map[string]string{
				"DATABASE_URL":          "postgres://x",
				"PROVIDER_BASE_URL":     "http://x",
				"DB_MAX_CONNS":          "many",
				"MIGRATE_ON_START":      "yes please",
				"PROVIDER_TIMEOUT":      "3",
				"PROVIDER_MAX_RETRIES":  "one",
				"BREAKER_FAILURE_RATIO": "half",
				"BREAKER_OPEN_TIMEOUT":  "30",
				"SHUTDOWN_TIMEOUT":      "soon",
				"LOG_LEVEL":             "verbose",
			},
			want: []string{"DB_MAX_CONNS", "MIGRATE_ON_START", "PROVIDER_TIMEOUT", "PROVIDER_MAX_RETRIES", "BREAKER_FAILURE_RATIO", "BREAKER_OPEN_TIMEOUT", "SHUTDOWN_TIMEOUT", "LOG_LEVEL"},
		},
		{
			name: "out of range",
			vars: map[string]string{
				"DATABASE_URL":         "postgres://x",
				"PROVIDER_BASE_URL":    "http://x",
				"DB_MAX_CONNS":         "0",
				"PROVIDER_TIMEOUT":     "0s",
				"PROVIDER_MAX_RETRIES": "-1",
				"BREAKER_OPEN_TIMEOUT": "0s",
				"SHUTDOWN_TIMEOUT":     "-5s",
			},
			want: []string{"DB_MAX_CONNS", "PROVIDER_TIMEOUT", "PROVIDER_MAX_RETRIES", "BREAKER_OPEN_TIMEOUT", "SHUTDOWN_TIMEOUT"},
		},
		{
			// The ratio is a fraction of requests: 0 would open on the first
			// failure, above 1 would never open, NaN never compares.
			name: "failure ratio outside (0, 1]",
			vars: map[string]string{"DATABASE_URL": "postgres://x", "PROVIDER_BASE_URL": "http://x", "BREAKER_FAILURE_RATIO": "1.5"},
			want: []string{"BREAKER_FAILURE_RATIO"},
		},
		{
			name: "zero failure ratio",
			vars: map[string]string{"DATABASE_URL": "postgres://x", "PROVIDER_BASE_URL": "http://x", "BREAKER_FAILURE_RATIO": "0"},
			want: []string{"BREAKER_FAILURE_RATIO"},
		},
		{
			name: "NaN failure ratio",
			vars: map[string]string{"DATABASE_URL": "postgres://x", "PROVIDER_BASE_URL": "http://x", "BREAKER_FAILURE_RATIO": "NaN"},
			want: []string{"BREAKER_FAILURE_RATIO"},
		},
		{
			name: "pool size beyond int32",
			vars: map[string]string{
				"DATABASE_URL":      "postgres://x",
				"PROVIDER_BASE_URL": "http://x",
				"DB_MAX_CONNS":      "3000000000",
			},
			want: []string{"DB_MAX_CONNS"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadConfig(env(tt.vars))
			if err == nil {
				t.Fatal("loadConfig succeeded, want error")
			}
			for _, name := range tt.want {
				if !strings.Contains(err.Error(), name) {
					t.Errorf("error does not name %s:\n%v", name, err)
				}
			}
		})
	}
}

// The DSN carries the database password: a config error must never echo it.
func TestLoadConfig_DoesNotLeakTheDatabaseURL(t *testing.T) {
	vars := requiredOnly()
	vars["DATABASE_URL"] = "postgres://app:s3cr3t@db:5432/x"
	vars["DB_MAX_CONNS"] = "nope"

	_, err := loadConfig(env(vars))
	if err == nil {
		t.Fatal("loadConfig succeeded, want error")
	}
	if strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("error leaks the password: %v", err)
	}
}

// withVars returns requiredOnly plus extra.
func withVars(extra map[string]string) map[string]string {
	vars := requiredOnly()
	for k, v := range extra {
		vars[k] = v
	}
	return vars
}

// H-02: positive durations are not enough. With the server limits of main
// (ReadTimeout 5 s, WriteTimeout 15 s) a request takes up to
// 5 s (body) + provider worst case + 5 s (persistence) + 0.5 s (response),
// and that must stay below WriteTimeout, which must stay below
// SHUTDOWN_TIMEOUT. With 1 retry the largest PROVIDER_TIMEOUT is just
// under 15 - 0.5 - 5 - 5 - 1.075 = 3.425 s.
func TestLoadConfig_H02_RejectsInconsistentTimeoutBudget(t *testing.T) {
	tests := []struct {
		name string
		vars map[string]string
		want string // variable the error must name; "" means valid
	}{
		{name: "plan defaults", vars: withVars(nil)},
		{name: "largest provider timeout with 1 retry", vars: withVars(map[string]string{"PROVIDER_TIMEOUT": "3424ms"})},
		{name: "largest provider timeout with 0 retries", vars: withVars(map[string]string{"PROVIDER_TIMEOUT": "4499ms", "PROVIDER_MAX_RETRIES": "0"})},
		{name: "smallest provider timeout", vars: withVars(map[string]string{"PROVIDER_TIMEOUT": "1001ms"})},
		{name: "smallest shutdown timeout", vars: withVars(map[string]string{"SHUTDOWN_TIMEOUT": "15001ms"})},

		{name: "provider timeout equal to the dial timeout", vars: withVars(map[string]string{"PROVIDER_TIMEOUT": "1s"}), want: "PROVIDER_TIMEOUT"},
		{name: "provider timeout below the dial timeout", vars: withVars(map[string]string{"PROVIDER_TIMEOUT": "500ms"}), want: "PROVIDER_TIMEOUT"},
		{name: "provider timeout overflows WriteTimeout with 1 retry", vars: withVars(map[string]string{"PROVIDER_TIMEOUT": "3425ms"}), want: "PROVIDER_TIMEOUT"},
		{name: "provider timeout overflows WriteTimeout with 0 retries", vars: withVars(map[string]string{"PROVIDER_TIMEOUT": "4500ms", "PROVIDER_MAX_RETRIES": "0"}), want: "PROVIDER_TIMEOUT"},
		{name: "provider timeout far above WriteTimeout", vars: withVars(map[string]string{"PROVIDER_TIMEOUT": "10s"}), want: "WriteTimeout"},
		{name: "negative retries", vars: withVars(map[string]string{"PROVIDER_MAX_RETRIES": "-1"}), want: "PROVIDER_MAX_RETRIES"},
		{name: "two retries", vars: withVars(map[string]string{"PROVIDER_MAX_RETRIES": "2"}), want: "PROVIDER_MAX_RETRIES"},
		{name: "shutdown equal to WriteTimeout", vars: withVars(map[string]string{"SHUTDOWN_TIMEOUT": "15s"}), want: "SHUTDOWN_TIMEOUT"},
		{name: "shutdown below WriteTimeout", vars: withVars(map[string]string{"SHUTDOWN_TIMEOUT": "5s"}), want: "SHUTDOWN_TIMEOUT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadConfig(env(tt.vars))
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("loadConfig: %v", err)
			case tt.want != "" && err == nil:
				t.Fatalf("loadConfig succeeded, want an error naming %s", tt.want)
			case tt.want != "" && !strings.Contains(err.Error(), tt.want):
				t.Errorf("error does not name %s:\n%v", tt.want, err)
			}
		})
	}
}

// The budget is checked against the server limits passed in, so a too
// short WriteTimeout (or a too long ReadTimeout) is caught too.
func TestCheckTimeBudget_H02_ServerLimits(t *testing.T) {
	cfg := config{ProviderTimeout: 3 * time.Second, ProviderMaxRetries: 1, ShutdownTimeout: 20 * time.Second}
	tests := []struct {
		name   string
		limits serverLimits
		want   string
	}{
		{name: "main's limits", limits: serverLimits{read: readTimeout, write: writeTimeout}},
		{name: "insufficient WriteTimeout", limits: serverLimits{read: 5 * time.Second, write: 14 * time.Second}, want: "WriteTimeout"},
		// The old ReadTimeout: 10 s + 4.075 s + 5 s + 0.5 s = 19.575 s > 15 s.
		{name: "body read eats the budget", limits: serverLimits{read: 10 * time.Second, write: 15 * time.Second}, want: "WriteTimeout"},
		{name: "WriteTimeout reaches SHUTDOWN_TIMEOUT", limits: serverLimits{read: 5 * time.Second, write: 20 * time.Second}, want: "SHUTDOWN_TIMEOUT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := errors.Join(checkTimeBudget(cfg, tt.limits)...)
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("checkTimeBudget: %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("checkTimeBudget = %v, want an error naming %s", err, tt.want)
			}
		})
	}
}

// The safety-net deadline of the provider call is the bound the budget
// assumes: for every configuration loadConfig accepts, even at its edges, a
// request whose provider call runs until that deadline still fits in
// WriteTimeout (H-02).
func TestProviderDeadline_H02_FitsTheCheckedBudget(t *testing.T) {
	tests := []struct {
		name string
		vars map[string]string
	}{
		{name: "plan defaults", vars: withVars(nil)},
		{name: "largest provider timeout with 1 retry", vars: withVars(map[string]string{"PROVIDER_TIMEOUT": "3424ms"})},
		{name: "largest provider timeout with 0 retries", vars: withVars(map[string]string{"PROVIDER_TIMEOUT": "4499ms", "PROVIDER_MAX_RETRIES": "0"})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := loadConfig(env(tt.vars))
			if err != nil {
				t.Fatalf("loadConfig: %v", err)
			}
			deadline := providerDeadline(cfg)
			if worst := provider.WorstCase(cfg.ProviderTimeout, cfg.ProviderMaxRetries); deadline < worst {
				t.Errorf("providerDeadline = %v, shorter than the client's worst case %v", deadline, worst)
			}
			if total := readTimeout + deadline + application.SaveDeadline + responseMargin; total >= writeTimeout {
				t.Errorf("request may take %v with providerDeadline %v, not below WriteTimeout %v", total, deadline, writeTimeout)
			}
		})
	}
}
