package application

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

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
