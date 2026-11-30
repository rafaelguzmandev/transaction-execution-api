package provider

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
)

// C-01: transactionId and code end up in PostgreSQL text columns. An answer
// carrying text that cannot be stored (NUL, invalid UTF-8) is invalid
// (UNKNOWN): the approval or rejection cannot be trusted as received.
func TestClient_FR11_C01_UnstorableIdentifiersAreInvalidResponse(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"P02 transactionId with NUL", 200, `{"transactionId":"txn\u0000789","status":"APPROVED","balance":5500.00}`},
		{"P02 transactionId invalid UTF-8", 200, "{\"transactionId\":\"txn\xff\",\"status\":\"APPROVED\",\"balance\":5500.00}"},
		{"P08 code with NUL", 422, `{"status":"REJECTED","code":"INSUFFICIENT\u0000FUNDS"}`},
		{"P08 code invalid UTF-8", 422, "{\"status\":\"REJECTED\",\"code\":\"INSUFFICIENT\xffFUNDS\"}"},
		{"P04 invalid UTF-8 outside strings", 200, "{\"transactionId\":\"txn-789\",\"status\":\"APPROVED\",\"balance\":5500.00}\xff"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fp := newFakeProvider(t, reply(tt.status, tt.body))
			c := newTestClient(t, fp.srv.URL, time.Second, nil)

			got, err := c.Execute(context.Background(), testRequest)

			if !errors.Is(err, application.ErrProviderInvalidResponse) {
				t.Fatalf("Execute = %+v, %v; want ErrProviderInvalidResponse", got, err)
			}
			assertOnlySentinel(t, err, application.ErrProviderInvalidResponse)
			if n := fp.hits.Load(); n != 1 {
				t.Errorf("provider received %d requests, want 1", n)
			}
		})
	}
}

// Control characters are storable: identifiers that carry them are kept as
// received, like any other text.
func TestClient_FR11_C01_IdentifiersWithControlCharactersAreKept(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   application.ProviderResult
	}{
		{"P01 transactionId with newline", 200, `{"transactionId":"txn\n789","status":"APPROVED","balance":5500.00}`,
			application.ProviderResult{Outcome: application.OutcomeApproved, TransactionID: "txn\n789", Balance: 550000}},
		{"P05 code with tab", 422, `{"status":"REJECTED","code":"INSUFFICIENT\tFUNDS"}`,
			application.ProviderResult{Outcome: application.OutcomeRejected, Code: "INSUFFICIENT\tFUNDS"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fp := newFakeProvider(t, reply(tt.status, tt.body))
			c := newTestClient(t, fp.srv.URL, time.Second, nil)

			got, err := c.Execute(context.Background(), testRequest)

			if err != nil || got != tt.want {
				t.Fatalf("Execute = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

// message is optional: an unstorable one is dropped with a WARN, and the
// confirmed rejection stays REJECTED instead of becoming uncertain.
func TestClient_FR11_C01_UnstorableMessageIsDroppedWithWarn(t *testing.T) {
	fp := newFakeProvider(t, reply(422, `{"status":"REJECTED","code":"INSUFFICIENT_FUNDS","message":"no\u0000funds"}`))
	c := newTestClient(t, fp.srv.URL, time.Second, nil)
	var logs bytes.Buffer
	c.logger = slog.New(slog.NewJSONHandler(&logs, nil))

	got, err := c.Execute(context.Background(), testRequest)

	want := application.ProviderResult{Outcome: application.OutcomeRejected, Code: "INSUFFICIENT_FUNDS"}
	if err != nil || got != want {
		t.Fatalf("Execute = %+v, %v; want %+v", got, err, want)
	}
	out := logs.String()
	if !strings.Contains(out, `"level":"WARN"`) || !strings.Contains(out, `"provider_code":"INSUFFICIENT_FUNDS"`) {
		t.Errorf("want a WARN log with provider_code, got %s", out)
	}
	if strings.Contains(out, `no\u0000funds`) {
		t.Errorf("log must not copy the message: %s", out)
	}
}

// Line breaks are storable: a message with them is kept as received.
func TestClient_FR11_C01_MessageWithLineBreaksIsKept(t *testing.T) {
	fp := newFakeProvider(t, reply(422, `{"status":"REJECTED","code":"INSUFFICIENT_FUNDS","message":"line 1\nline 2\ttab"}`))
	c := newTestClient(t, fp.srv.URL, time.Second, nil)

	got, err := c.Execute(context.Background(), testRequest)

	if err != nil || got.Outcome != application.OutcomeRejected || got.Message != "line 1\nline 2\ttab" {
		t.Fatalf("Execute = %+v, %v; want REJECTED keeping the message", got, err)
	}
}
