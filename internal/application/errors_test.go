package application

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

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
