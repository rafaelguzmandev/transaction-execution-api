package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// fakeExecutor records every call and answers with tx and err. If panicWith
// is set it panics instead, to exercise the recover middleware.
type fakeExecutor struct {
	calls     int
	got       application.ExecuteCommand
	tx        domain.Transaction
	err       error
	panicWith any
}

func (f *fakeExecutor) Execute(_ context.Context, cmd application.ExecuteCommand) (domain.Transaction, error) {
	f.calls++
	f.got = cmd
	if f.panicWith != nil {
		panic(f.panicWith)
	}
	return f.tx, f.err
}

// fakeLister records every call and answers with res and err.
type fakeLister struct {
	calls int
	got   application.ListQuery
	res   application.ListResult
	err   error
}

func (f *fakeLister) List(_ context.Context, q application.ListQuery) (application.ListResult, error) {
	f.calls++
	f.got = q
	return f.res, f.err
}

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

// server bundles the handler under test with its fakes and captured logs.
type server struct {
	handler http.Handler
	exec    *fakeExecutor
	list    *fakeLister
	logs    *bytes.Buffer
}

func newServer() *server {
	s := &server{exec: &fakeExecutor{}, list: &fakeLister{}, logs: &bytes.Buffer{}}
	logger := slog.New(slog.NewJSONHandler(s.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s.handler = WithRequestID(New(s.exec, s.list, fixedClock{t: challengeCreatedAt}, logger))
	return s
}

func (s *server) do(req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, req)
	return rec
}

func (s *server) post(body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/transactions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return s.do(req)
}

func (s *server) get(target string) *httptest.ResponseRecorder {
	return s.do(httptest.NewRequestWithContext(context.Background(), http.MethodGet, target, nil))
}

// logLines parses the JSON log lines written so far.
func (s *server) logLines(t *testing.T) []map[string]any {
	t.Helper()
	var lines []map[string]any
	dec := json.NewDecoder(bytes.NewReader(s.logs.Bytes()))
	for {
		var m map[string]any
		if err := dec.Decode(&m); err == io.EOF {
			return lines
		} else if err != nil {
			t.Fatalf("invalid log line: %v\n%s", err, s.logs.String())
		}
		lines = append(lines, m)
	}
}

// logLine returns the first log line with message msg, failing if none.
func (s *server) logLine(t *testing.T, msg string) map[string]any {
	t.Helper()
	for _, l := range s.logLines(t) {
		if l["msg"] == msg {
			return l
		}
	}
	t.Fatalf("no log line %q in:\n%s", msg, s.logs.String())
	return nil
}

// The challenge example (spec §5.1).
var challengeCreatedAt = time.Date(2025, 3, 15, 10, 30, 0, 0, time.UTC)

const challengeRequest = `{
  "accountId": "acc-123456",
  "type": "CREDIT",
  "amount": 1500.00,
  "currency": "MXN",
  "description": "Transferencia recibida"
}`

const challengeResponse = `{
  "id": "uuid-generado",
  "accountId": "acc-123456",
  "type": "CREDIT",
  "amount": 1500.00,
  "currency": "MXN",
  "description": "Transferencia recibida",
  "status": "EXECUTED",
  "providerTransactionId": "txn-789",
  "balanceAfter": 5500.00,
  "createdAt": "2025-03-15T10:30:00Z"
}`

// newTx builds an unresolved transaction like the challenge example; a nil
// description means it was not sent.
func newTx(t *testing.T, id string, txType domain.Type, description *string) domain.Transaction {
	t.Helper()
	amount := domain.Money(150000)
	tx, err := domain.NewTransaction(domain.NewTransactionParams{
		ID:          id,
		AccountID:   "acc-123456",
		Type:        txType,
		Amount:      &amount,
		Currency:    "MXN",
		Description: description,
		CreatedAt:   challengeCreatedAt,
	})
	if err != nil {
		t.Fatalf("NewTransaction: %v", err)
	}
	return tx
}

func executedTx(t *testing.T) domain.Transaction {
	t.Helper()
	tx, err := newTx(t, "uuid-generado", domain.TypeCredit, new("Transferencia recibida")).
		MarkExecuted("txn-789", 550000, challengeCreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func rejectedTx(t *testing.T) domain.Transaction {
	t.Helper()
	tx, err := newTx(t, "tx-rejected", domain.TypeDebit, nil).
		MarkRejected("INSUFFICIENT_FUNDS", "The account does not have enough balance to complete the transaction")
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func failedTx(t *testing.T) domain.Transaction {
	t.Helper()
	tx, err := newTx(t, "tx-failed", domain.TypeCredit, nil).
		MarkFailed(application.FailureCodeProviderUnavailable, "The provider could not be reached; the transaction was not executed.")
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func unknownTx(t *testing.T, code string) domain.Transaction {
	t.Helper()
	tx, err := newTx(t, "tx-unknown", domain.TypeCredit, nil).
		MarkUnknown(code, "The provider did not respond in time and may have executed the transaction.")
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

// assertJSON fails unless got is a JSON object with exactly the members of
// want, each with the same raw value (after compacting). Comparing raw text
// keeps "1500.00" distinct from "1500" and null distinct from absent.
func assertJSON(t *testing.T, got []byte, want string) {
	t.Helper()
	g, w := rawObject(t, got), rawObject(t, []byte(want))
	gk, wk := sortedKeys(g), sortedKeys(w)
	if !slices.Equal(gk, wk) {
		t.Fatalf("members = %v, want %v\nbody: %s", gk, wk, got)
	}
	for _, k := range wk {
		if !bytes.Equal(compact(t, g[k]), compact(t, w[k])) {
			t.Errorf("%s = %s, want %s", k, g[k], w[k])
		}
	}
}

func rawObject(t *testing.T, b []byte) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not a JSON object: %v\n%s", err, b)
	}
	return m
}

func sortedKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func compact(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, b); err != nil {
		t.Fatalf("compact %s: %v", b, err)
	}
	return buf.Bytes()
}

func assertStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d\nbody: %s", rec.Code, want, rec.Body.String())
	}
}

func assertContentType(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if got := rec.Header().Get("Content-Type"); got != want {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}
}
