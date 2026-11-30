package main

import (
	"log/slog"
	"strings"
	"testing"
	"time"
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
