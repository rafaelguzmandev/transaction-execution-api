package application

import (
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Execute maps each sentinel to a different status and HTTP code (plan §3),
// so none may match another through errors.Is.
func TestErrors_FR11_SentinelsAreDistinct(t *testing.T) {
	sentinels := map[string]error{
		"ErrProviderUnavailable":     ErrProviderUnavailable,
		"ErrProviderTimeout":         ErrProviderTimeout,
		"ErrProviderInvalidResponse": ErrProviderInvalidResponse,
		"ErrPersistence":             ErrPersistence,
	}
	for name, err := range sentinels {
		for other, target := range sentinels {
			if name == other {
				continue
			}
			if errors.Is(err, target) {
				t.Errorf("errors.Is(%s, %s) = true, want false", name, other)
			}
		}
	}
}

func TestErrors_FR11_SentinelsSurviveWrapping(t *testing.T) {
	for _, sentinel := range []error{ErrProviderUnavailable, ErrProviderTimeout, ErrProviderInvalidResponse, ErrPersistence} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			wrapped := fmt.Errorf("execute: %w", sentinel)
			if !errors.Is(wrapped, sentinel) {
				t.Fatalf("errors.Is(wrapped, %v) = false, want true", sentinel)
			}
		})
	}
}

// P-02: an approval we cannot trust is still ErrProviderInvalidResponse, but
// keeps the provider's id (if readable) so it can be logged for reconciliation.
func TestInvalidResponseError_FR11_IsInvalidResponseAndKeepsProviderID(t *testing.T) {
	cause := errors.New("balance is not a valid amount")
	err := fmt.Errorf("provider: %w", &InvalidResponseError{
		ProviderTransactionID: "txn-789",
		Err:                   cause,
	})

	if !errors.Is(err, ErrProviderInvalidResponse) {
		t.Fatal("errors.Is(err, ErrProviderInvalidResponse) = false, want true")
	}
	if !errors.Is(err, cause) {
		t.Fatal("errors.Is(err, cause) = false, want true")
	}
	if errors.Is(err, ErrProviderTimeout) || errors.Is(err, ErrProviderUnavailable) {
		t.Fatal("InvalidResponseError must not match other provider errors")
	}
	var ire *InvalidResponseError
	if !errors.As(err, &ire) {
		t.Fatal("errors.As(err, *InvalidResponseError) = false, want true")
	}
	if ire.ProviderTransactionID != "txn-789" {
		t.Fatalf("ProviderTransactionID = %q, want %q", ire.ProviderTransactionID, "txn-789")
	}
	if msg := err.Error(); !strings.Contains(msg, ErrProviderInvalidResponse.Error()) || !strings.Contains(msg, cause.Error()) {
		t.Fatalf("Error() = %q, want it to mention the sentinel and the cause", msg)
	}
}

func TestInvalidResponseError_FR11_WithoutCause(t *testing.T) {
	err := &InvalidResponseError{}
	if !errors.Is(err, ErrProviderInvalidResponse) {
		t.Fatal("errors.Is(err, ErrProviderInvalidResponse) = false, want true")
	}
	if got := err.Error(); got != ErrProviderInvalidResponse.Error() {
		t.Fatalf("Error() = %q, want %q", got, ErrProviderInvalidResponse.Error())
	}
}

// Dependency rule (constitution §5): application may import the stdlib and
// domain, never an adapter; and domain must not import application (guarded
// by TestDomain_ImportsOnlyStdlib).
func TestApplication_ImportsOnlyStdlibAndDomain(t *testing.T) {
	const domainPkg = "github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			first, _, _ := strings.Cut(path, "/")
			if path != domainPkg && strings.Contains(first, ".") {
				t.Errorf("%s imports %q; application may only import the stdlib and domain", name, path)
			}
		}
	}
}

// P-13 is a kind of "never sent": it must match ErrProviderUnavailable and
// nothing uncertain, or an open breaker could be answered as UNKNOWN.
func TestCircuitOpenError_S06_IsOnlyProviderUnavailable(t *testing.T) {
	err := fmt.Errorf("transaction x: %w", &CircuitOpenError{RetryAfter: time.Second})

	if !errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("errors.Is(err, ErrProviderUnavailable) = false, want true")
	}
	for _, other := range []error{ErrProviderTimeout, ErrProviderInvalidResponse, ErrPersistence} {
		if errors.Is(err, other) {
			t.Errorf("errors.Is(err, %v) = true, want false", other)
		}
	}
	if !strings.Contains(err.Error(), "circuit breaker") {
		t.Errorf("Error() = %q, want it to mention the circuit breaker", err.Error())
	}
}
