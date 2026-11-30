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

var generatedRequestID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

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

func TestRequestID_NFR03_PropagatesAValidIncomingID(t *testing.T) {
	s := newServer()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/transactions", nil)
	req.Header.Set("X-Request-Id", "abc-123_X.9")

	rec := s.do(req)

	if got := rec.Header().Get("X-Request-Id"); got != "abc-123_X.9" {
		t.Errorf("X-Request-Id = %q, want the incoming one", got)
	}
	if got := s.logLine(t, "http request")["request_id"]; got != "abc-123_X.9" {
		t.Errorf("logged request_id = %v, want the incoming one", got)
	}
}

// main wraps the whole mux, probes included, and New wraps the API again: a
// request must keep the one id the outer layer gave it, in the header and in
// the context the logs read.
func TestRequestID_NFR03_NestedMiddlewareKeepsTheOuterID(t *testing.T) {
	ctxID := func(r *http.Request) string {
		id, _ := r.Context().Value(requestIDKey{}).(string)
		return id
	}
	var outerID, innerID string
	inner := WithRequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		innerID = ctxID(r)
	}))
	outer := WithRequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outerID = ctxID(r)
		inner.ServeHTTP(w, r)
	}))
	rec := httptest.NewRecorder()

	outer.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil))

	if !generatedRequestID.MatchString(outerID) {
		t.Fatalf("outer id = %q, want a generated id", outerID)
	}
	if innerID != outerID {
		t.Errorf("inner id = %q, want the outer %q", innerID, outerID)
	}
	if got := rec.Header().Get("X-Request-Id"); got != outerID {
		t.Errorf("X-Request-Id = %q, want the outer %q", got, outerID)
	}
}

// An incoming id is copied to logs and headers, so anything that could forge
// log lines or grow without bound is replaced.
func TestRequestID_NFR03_ReplacesAnUnsafeIncomingID(t *testing.T) {
	for _, id := range []string{"has space", "new\nline", `quote"`, strings.Repeat("a", 129), "ñ"} {
		t.Run(fmt.Sprintf("%.20q", id), func(t *testing.T) {
			s := newServer()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/transactions", nil)
			req.Header.Set("X-Request-Id", id)

			got := s.do(req).Header().Get("X-Request-Id")

			if got == id || !generatedRequestID.MatchString(got) {
				t.Errorf("X-Request-Id = %q, want a new generated id", got)
			}
		})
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

// spec §6.3 note: in P-02 the provider id that could be read is logged at
// ERROR next to our id, for reconciliation.
func TestLogs_P02_InvalidApprovalLogsTheProviderIDAtError(t *testing.T) {
	s := newServer()
	s.exec.tx = unknownTx(t, application.FailureCodeProviderInvalidResponse)
	s.exec.err = fmt.Errorf("transaction tx-unknown: %w",
		&application.InvalidResponseError{ProviderTransactionID: "txn-orphan", Err: errors.New("balance has 3 decimals")})

	rec := s.post(challengeRequest)

	assertStatus(t, rec, http.StatusBadGateway)
	l := s.logLine(t, "transaction processed")
	if l["level"] != "ERROR" || l["transaction_id"] != "tx-unknown" || l["provider_transaction_id"] != "txn-orphan" {
		t.Errorf("outcome log = %v", l)
	}
}

// spec §6.4: always ERROR with transaction_id, account_id,
// transaction_status and provider_transaction_id.
func TestLogs_S13_PersistenceFailureIsLoggedForReconciliation(t *testing.T) {
	s := newServer()
	s.exec.tx = executedTx(t)
	// Shaped like the use case's return (plan §3): it carries the provider id.
	s.exec.err = &application.PersistenceError{
		TransactionID:         "uuid-generado",
		ProviderTransactionID: "txn-789",
		Err:                   errors.New("pq: down"),
	}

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
