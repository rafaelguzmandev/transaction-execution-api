package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
)

var generatedRequestID = regexp.MustCompile(`^[A-Z2-7]{26}$`)

func TestRequestID_NFR03_GeneratesOneWhenMissing(t *testing.T) {
	s := newServer()

	first := s.get("/transactions").Header().Get("X-Request-Id")
	second := s.get("/transactions").Header().Get("X-Request-Id")

	if !generatedRequestID.MatchString(first) {
		t.Fatalf("X-Request-Id = %q, want a generated id", first)
	}
	if first == second {
		t.Errorf("two requests got the same id %q", first)
	}
}

// The service always generates its own id: an incoming one is never copied
// to logs or headers, so it cannot forge log lines or grow without bound.
func TestRequestID_NFR03_IgnoresTheIncomingID(t *testing.T) {
	s := newServer()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/transactions", nil)
	req.Header.Set("X-Request-Id", "abc-123")

	rec := s.do(req)

	got := rec.Header().Get("X-Request-Id")
	if got == "abc-123" || !generatedRequestID.MatchString(got) {
		t.Errorf("X-Request-Id = %q, want a new generated id", got)
	}
	if logged := s.logLine(t, "http request")["request_id"]; logged != got {
		t.Errorf("logged request_id = %v, want %q", logged, got)
	}
}

func TestRecover_ReturnsAGeneric500AndLogsThePanic(t *testing.T) {
	s := newServer()
	s.exec.panicWith = "boom: secret internal state"

	rec := s.post(challengeRequest)

	assertStatus(t, rec, http.StatusInternalServerError)
	assertContentType(t, rec, "application/problem+json")
	assertJSON(t, rec.Body.Bytes(), `{"type": "/problems/internal-error", "title": "Internal error", "status": 500}`)
	if rec.Header().Get("X-Request-Id") == "" {
		t.Error("X-Request-Id missing on a recovered panic")
	}

	l := s.logLine(t, "panic recovered")
	if l["level"] != "ERROR" || l["panic"] != "boom: secret internal state" || l["request_id"] == nil || l["stack"] == nil {
		t.Errorf("panic log = %v", l)
	}
	if got := s.logLine(t, "http request")["status"]; got != float64(500) {
		t.Errorf("access log status = %v, want 500", got)
	}
}

// http.ErrAbortHandler is how a handler asks net/http to abort the response
// silently; it must not be turned into a 500.
func TestRecover_RepanicsErrAbortHandler(t *testing.T) {
	s := newServer()
	s.exec.panicWith = http.ErrAbortHandler

	defer func() {
		p := recover()
		if err, ok := p.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
			t.Errorf("recovered %v, want http.ErrAbortHandler", p)
		}
	}()
	s.post(challengeRequest)
	t.Error("the panic was swallowed")
}

func TestLogs_NFR03_AccessLogHasRequestIDMethodPathAndStatus(t *testing.T) {
	s := newServer()
	s.exec.tx = executedTx(t)

	rec := s.post(challengeRequest)

	l := s.logLine(t, "http request")
	if l["level"] != "INFO" || l["method"] != "POST" || l["path"] != "/transactions" ||
		l["status"] != float64(201) || l["request_id"] != rec.Header().Get("X-Request-Id") {
		t.Errorf("access log = %v", l)
	}
	if _, ok := l["duration_ms"]; !ok {
		t.Errorf("access log without duration_ms: %v", l)
	}
}

func TestLogs_NFR03_TransactionOutcomeCarriesCorrelationIDs(t *testing.T) {
	s := newServer()
	s.exec.tx = executedTx(t)

	rec := s.post(challengeRequest)

	l := s.logLine(t, "transaction processed")
	if l["level"] != "INFO" || l["transaction_id"] != "uuid-generado" || l["status"] != "EXECUTED" ||
		l["provider_transaction_id"] != "txn-789" || l["request_id"] != rec.Header().Get("X-Request-Id") {
		t.Errorf("outcome log = %v", l)
	}
}

func TestLogs_NFR03_UncertainOutcomeIsAWarning(t *testing.T) {
	s := newServer()
	s.exec.tx = unknownTx(t, application.FailureCodeProviderTimeout)
	s.exec.err = fmt.Errorf("transaction tx-unknown: %w", application.ErrProviderTimeout)

	s.post(challengeRequest)

	l := s.logLine(t, "transaction processed")
	if l["level"] != "WARN" || l["transaction_id"] != "tx-unknown" || l["status"] != "UNKNOWN" || l["error"] == nil {
		t.Errorf("outcome log = %v", l)
	}
	if _, ok := l["provider_transaction_id"]; ok {
		t.Errorf("provider_transaction_id logged without one: %v", l)
	}
}

// spec §6.4: always ERROR with transaction_id, account_id,
// transaction_status and provider_transaction_id.
func TestLogs_S13_PersistenceFailureIsLoggedForReconciliation(t *testing.T) {
	s := newServer()
	s.exec.tx = executedTx(t)
	// Shaped like the use case's return: the provider id is in the transaction.
	s.exec.err = &application.PersistenceError{TransactionID: "uuid-generado", Err: errors.New("pq: down")}

	s.post(challengeRequest)

	l := s.logLine(t, "transaction could not be recorded")
	if l["level"] != "ERROR" || l["transaction_id"] != "uuid-generado" || l["account_id"] != "acc-123456" ||
		l["transaction_status"] != "EXECUTED" || l["provider_transaction_id"] != "txn-789" || l["error"] == nil {
		t.Errorf("persistence log = %v", l)
	}
}

// Constitution §7: description and bodies never reach the logs.
func TestLogs_NFR03_NeverLogDescriptionOrBodies(t *testing.T) {
	s := newServer()
	s.exec.tx = executedTx(t)

	s.post(`{"accountId":"acc-123456","type":"CREDIT","amount":1500.00,"currency":"MXN","description":"Transferencia recibida"}`)
	s.post(`{"accountId":"acc-123456","description":"Transferencia recibida","bogus":1}`)

	if strings.Contains(s.logs.String(), "Transferencia recibida") {
		t.Errorf("description leaked into logs:\n%s", s.logs)
	}
	if strings.Contains(s.logs.String(), `"amount"`) {
		t.Errorf("request body leaked into logs:\n%s", s.logs)
	}
}
