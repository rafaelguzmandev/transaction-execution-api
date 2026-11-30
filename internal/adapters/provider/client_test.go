package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

const executePath = "/provider/v1/execute"

// testRequest is a valid provider request; its amount has cents so the test
// sees the exact decimal text on the wire.
var testRequest = application.ProviderRequest{
	AccountID: "acc-123",
	Type:      domain.TypeDebit,
	Amount:    domain.Money(150050),
	Currency:  "MXN",
}

// fakeProvider is an httptest server that counts the requests it receives and
// keeps the last body and headers. respond writes the answer.
type fakeProvider struct {
	srv  *httptest.Server
	hits atomic.Int32

	mu      sync.Mutex
	body    []byte
	headers http.Header
	method  string
	path    string
}

func newFakeProvider(t *testing.T, respond http.HandlerFunc) *fakeProvider {
	t.Helper()
	fp := &fakeProvider{}
	fp.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fp.mu.Lock()
		fp.body, fp.headers, fp.method, fp.path = body, r.Header.Clone(), r.Method, r.URL.Path
		fp.mu.Unlock()
		fp.hits.Add(1)
		respond(w, r)
	}))
	t.Cleanup(fp.srv.Close)
	return fp
}

// reply answers with a fixed status and body, without Content-Type: the
// client must decide by the body alone (spec §5.3).
func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// testClient builds a client with fast test seams: the backoff wait is
// recorded instead of slept, and the jitter is fixed.
type testClient struct {
	*Client
	dials  atomic.Int32
	sleeps []time.Duration
}

func newTestClient(t *testing.T, baseURL string, timeout time.Duration, dial dialFunc) *testClient {
	t.Helper()
	tc := &testClient{}
	if dial == nil {
		dial = (&net.Dialer{Timeout: DialTimeout}).DialContext
	}
	counted := func(ctx context.Context, network, addr string) (net.Conn, error) {
		tc.dials.Add(1)
		return dial(ctx, network, addr)
	}
	c, err := newClient(Config{BaseURL: baseURL, Timeout: timeout, MaxRetries: 1}, counted)
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	c.sleep = func(ctx context.Context, d time.Duration) error {
		tc.sleeps = append(tc.sleeps, d)
		return ctx.Err()
	}
	t.Cleanup(c.http.CloseIdleConnections)
	tc.Client = c
	return tc
}

const (
	approvedBody = `{"transactionId":"txn-789","status":"APPROVED","balance":5500.00,"executedAt":"2025-03-15T10:30:00Z"}`
	rejectedBody = `{"status":"REJECTED","code":"INSUFFICIENT_FUNDS","message":"The account does not have enough balance to complete the transaction"}`
)

func TestClient_FR07_SendsExactlyFourFields(t *testing.T) {
	fp := newFakeProvider(t, reply(http.StatusOK, approvedBody))
	c := newTestClient(t, fp.srv.URL, time.Second, nil)

	if _, err := c.Execute(context.Background(), testRequest); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	fp.mu.Lock()
	defer fp.mu.Unlock()
	if fp.method != http.MethodPost || fp.path != executePath {
		t.Errorf("request = %s %s, want POST %s", fp.method, fp.path, executePath)
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(fp.body, &fields); err != nil {
		t.Fatalf("body is not a JSON object: %v (%s)", err, fp.body)
	}
	want := map[string]string{
		"accountId": `"acc-123"`,
		"type":      `"DEBIT"`,
		"amount":    `1500.50`, // exact decimal text, never a float
		"currency":  `"MXN"`,
	}
	if len(fields) != len(want) {
		t.Errorf("body has %d fields, want exactly %d: %s", len(fields), len(want), fp.body)
	}
	for name, raw := range want {
		if got := string(fields[name]); got != raw {
			t.Errorf("field %q = %s, want %s", name, got, raw)
		}
	}
	if _, ok := fields["description"]; ok {
		t.Error("description must never be sent to the provider")
	}

	if ct := fp.headers.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	// Only protocol headers: nothing of the business contract travels as a
	// header (spec §5.3).
	allowed := []string{"Accept-Encoding", "Content-Length", "Content-Type", "User-Agent"}
	for name := range fp.headers {
		if !slices.Contains(allowed, name) {
			t.Errorf("unexpected header %q sent to the provider", name)
		}
	}
}

func TestClient_FR07_JoinsEndpointToBaseURL(t *testing.T) {
	fp := newFakeProvider(t, reply(http.StatusOK, approvedBody))
	c := newTestClient(t, fp.srv.URL+"/", time.Second, nil)

	if _, err := c.Execute(context.Background(), testRequest); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if fp.path != executePath {
		t.Errorf("path = %q, want %q", fp.path, executePath)
	}
}

// TestClient_FR11_ResponseMatrix covers rows P-01…P-09 of spec §6.3. Every
// case must reach the provider exactly once: none of them is retried.
func TestClient_FR11_ResponseMatrix(t *testing.T) {
	padding := strings.Repeat("x", maxResponseBytes)
	// A valid approval padded with an unknown field up to exactly 64 KiB.
	atLimit := `{"transactionId":"txn-789","status":"APPROVED","balance":5500.00,"pad":""}`
	atLimit = strings.Replace(atLimit, `"pad":""`, `"pad":"`+strings.Repeat("x", maxResponseBytes-len(atLimit))+`"`, 1)

	tests := []struct {
		name   string
		status int
		body   string

		wantOutcome application.ProviderOutcome // set for confirmed answers
		wantResult  application.ProviderResult  // compared when wantOutcome is set
		wantErr     error                       // sentinel otherwise
		wantProvTx  string                      // InvalidResponseError.ProviderTransactionID
	}{
		// P-01: 2xx + valid approval → EXECUTED.
		{
			name: "P01 200 APPROVED", status: 200, body: approvedBody,
			wantOutcome: application.OutcomeApproved,
			wantResult: application.ProviderResult{
				Outcome: application.OutcomeApproved, TransactionID: "txn-789",
				Balance: 550000, ExecutedAt: time.Date(2025, 3, 15, 10, 30, 0, 0, time.UTC),
			},
		},
		{
			name: "P01 201 APPROVED negative balance with cents", status: 201,
			body:        `{"transactionId":"t1","status":"APPROVED","balance":-12.5,"executedAt":"2025-03-15T10:30:00-06:00"}`,
			wantOutcome: application.OutcomeApproved,
			wantResult: application.ProviderResult{
				Outcome: application.OutcomeApproved, TransactionID: "t1",
				Balance: -1250, ExecutedAt: time.Date(2025, 3, 15, 16, 30, 0, 0, time.UTC),
			},
		},
		{
			name: "P01 extra fields are ignored", status: 200,
			body:        `{"transactionId":"txn-789","status":"APPROVED","balance":5500.00,"executedAt":"2025-03-15T10:30:00Z","fee":1.5,"meta":{"a":[1,2]}}`,
			wantOutcome: application.OutcomeApproved,
			wantResult: application.ProviderResult{
				Outcome: application.OutcomeApproved, TransactionID: "txn-789",
				Balance: 550000, ExecutedAt: time.Date(2025, 3, 15, 10, 30, 0, 0, time.UTC),
			},
		},
		{
			name: "P01 body of exactly 64 KiB is read", status: 200, body: atLimit,
			wantOutcome: application.OutcomeApproved,
			wantResult: application.ProviderResult{
				Outcome: application.OutcomeApproved, TransactionID: "txn-789", Balance: 550000,
			},
		},
		{
			name: "P01 missing executedAt keeps the approval", status: 200,
			body:        `{"transactionId":"txn-789","status":"APPROVED","balance":5500.00}`,
			wantOutcome: application.OutcomeApproved,
			wantResult: application.ProviderResult{
				Outcome: application.OutcomeApproved, TransactionID: "txn-789", Balance: 550000,
			},
		},
		{
			name: "P01 invalid executedAt keeps the approval", status: 200,
			body:        `{"transactionId":"txn-789","status":"APPROVED","balance":5500.00,"executedAt":"15/03/2025"}`,
			wantOutcome: application.OutcomeApproved,
			wantResult: application.ProviderResult{
				Outcome: application.OutcomeApproved, TransactionID: "txn-789", Balance: 550000,
			},
		},

		// P-02: 2xx + incomplete or invalid approval → UNKNOWN.
		{name: "S20 P02 missing transactionId", status: 200, body: `{"status":"APPROVED","balance":5500.00}`, wantErr: application.ErrProviderInvalidResponse},
		{name: "P02 empty transactionId", status: 200, body: `{"transactionId":"","status":"APPROVED","balance":5500.00}`, wantErr: application.ErrProviderInvalidResponse},
		{name: "P02 transactionId of wrong type", status: 200, body: `{"transactionId":789,"status":"APPROVED","balance":5500.00}`, wantErr: application.ErrProviderInvalidResponse},
		{name: "P02 missing balance", status: 200, body: `{"transactionId":"txn-789","status":"APPROVED"}`, wantErr: application.ErrProviderInvalidResponse, wantProvTx: "txn-789"},
		{name: "P02 null balance", status: 200, body: `{"transactionId":"txn-789","status":"APPROVED","balance":null}`, wantErr: application.ErrProviderInvalidResponse, wantProvTx: "txn-789"},
		{name: "P02 balance as string", status: 200, body: `{"transactionId":"txn-789","status":"APPROVED","balance":"5500.00"}`, wantErr: application.ErrProviderInvalidResponse, wantProvTx: "txn-789"},
		{name: "S20 P02 balance with 3 decimals", status: 200, body: `{"transactionId":"txn-789","status":"APPROVED","balance":5500.001}`, wantErr: application.ErrProviderInvalidResponse, wantProvTx: "txn-789"},
		{name: "P02 balance with exponent", status: 200, body: `{"transactionId":"txn-789","status":"APPROVED","balance":5.5e3}`, wantErr: application.ErrProviderInvalidResponse, wantProvTx: "txn-789"},
		{name: "P02 balance out of range", status: 200, body: `{"transactionId":"txn-789","status":"APPROVED","balance":99999999999999999999}`, wantErr: application.ErrProviderInvalidResponse, wantProvTx: "txn-789"},

		// P-03: 2xx + REJECTED is a contradiction → UNKNOWN.
		{name: "S19 P03 200 REJECTED", status: 200, body: rejectedBody, wantErr: application.ErrProviderInvalidResponse},

		// P-04: 2xx + invalid body or unknown status → UNKNOWN.
		{name: "P04 malformed JSON", status: 200, body: `{"status":"APPROVED",`, wantErr: application.ErrProviderInvalidResponse},
		{name: "P04 empty body", status: 200, body: ``, wantErr: application.ErrProviderInvalidResponse},
		{name: "P04 HTML", status: 200, body: `<html>ok</html>`, wantErr: application.ErrProviderInvalidResponse},
		{name: "P04 JSON array", status: 200, body: `[]`, wantErr: application.ErrProviderInvalidResponse},
		{name: "P04 trailing garbage", status: 200, body: approvedBody + `x`, wantErr: application.ErrProviderInvalidResponse},
		{name: "P04 unknown status", status: 200, body: `{"transactionId":"txn-789","status":"PENDING","balance":5500.00}`, wantErr: application.ErrProviderInvalidResponse},
		{name: "P04 lowercase status", status: 200, body: `{"transactionId":"txn-789","status":"approved","balance":5500.00}`, wantErr: application.ErrProviderInvalidResponse},
		{name: "P04 missing status", status: 200, body: `{"transactionId":"txn-789","balance":5500.00}`, wantErr: application.ErrProviderInvalidResponse},
		{name: "P04 body over 64 KiB", status: 200, body: `{"transactionId":"txn-789","status":"APPROVED","balance":5500.00,"pad":"` + padding + `"}`, wantErr: application.ErrProviderInvalidResponse},

		// P-05: 4xx + valid rejection → REJECTED.
		{
			name: "P05 422 REJECTED", status: 422, body: rejectedBody,
			wantOutcome: application.OutcomeRejected,
			wantResult: application.ProviderResult{
				Outcome: application.OutcomeRejected, Code: "INSUFFICIENT_FUNDS",
				Message: "The account does not have enough balance to complete the transaction",
			},
		},
		{
			name: "P05 400 REJECTED without message and with extra fields", status: 400,
			body:        `{"status":"REJECTED","code":"ACCOUNT_BLOCKED","traceId":"abc"}`,
			wantOutcome: application.OutcomeRejected,
			wantResult:  application.ProviderResult{Outcome: application.OutcomeRejected, Code: "ACCOUNT_BLOCKED"},
		},

		// P-06: 5xx + valid rejection → REJECTED (definitive, never retried).
		{
			name: "P06 500 REJECTED", status: 500,
			body:        `{"status":"REJECTED","code":"INTERNAL_ERROR","message":"The provider could not process the transaction"}`,
			wantOutcome: application.OutcomeRejected,
			wantResult: application.ProviderResult{
				Outcome: application.OutcomeRejected, Code: "INTERNAL_ERROR",
				Message: "The provider could not process the transaction",
			},
		},
		{
			name: "P06 503 REJECTED", status: 503, body: `{"status":"REJECTED","code":"MAINTENANCE"}`,
			wantOutcome: application.OutcomeRejected,
			wantResult:  application.ProviderResult{Outcome: application.OutcomeRejected, Code: "MAINTENANCE"},
		},

		// P-07: 4xx/5xx + APPROVED is a contradiction → UNKNOWN.
		{name: "S19 P07 422 APPROVED", status: 422, body: approvedBody, wantErr: application.ErrProviderInvalidResponse, wantProvTx: "txn-789"},
		{name: "S19 P07 500 APPROVED", status: 500, body: approvedBody, wantErr: application.ErrProviderInvalidResponse, wantProvTx: "txn-789"},

		// P-08: 4xx/5xx + invalid body → UNKNOWN.
		{name: "P08 500 HTML", status: 500, body: `<html>Internal Server Error</html>`, wantErr: application.ErrProviderInvalidResponse},
		{name: "P08 502 empty body", status: 502, body: ``, wantErr: application.ErrProviderInvalidResponse},
		{name: "P08 404 unknown status", status: 404, body: `{"status":"NOT_FOUND"}`, wantErr: application.ErrProviderInvalidResponse},
		{name: "P08 422 REJECTED without code", status: 422, body: `{"status":"REJECTED","message":"no code"}`, wantErr: application.ErrProviderInvalidResponse},
		{name: "P08 422 REJECTED with empty code", status: 422, body: `{"status":"REJECTED","code":""}`, wantErr: application.ErrProviderInvalidResponse},
		{name: "P08 422 REJECTED with numeric code", status: 422, body: `{"status":"REJECTED","code":51}`, wantErr: application.ErrProviderInvalidResponse},
		{name: "P08 500 body over 64 KiB", status: 500, body: `{"status":"REJECTED","code":"X","pad":"` + padding + `"}`, wantErr: application.ErrProviderInvalidResponse},

		// P-09: 3xx is never followed → UNKNOWN.
		{name: "S23 P09 302 with approval body", status: 302, body: approvedBody, wantErr: application.ErrProviderInvalidResponse},
		{name: "P09 301", status: 301, body: ``, wantErr: application.ErrProviderInvalidResponse},
		{name: "P09 304", status: 304, body: ``, wantErr: application.ErrProviderInvalidResponse},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fp := newFakeProvider(t, reply(tt.status, tt.body))
			c := newTestClient(t, fp.srv.URL, time.Second, nil)

			got, err := c.Execute(context.Background(), testRequest)

			if hits := fp.hits.Load(); hits != 1 {
				t.Errorf("provider received %d requests, want exactly 1", hits)
			}
			if len(c.sleeps) != 0 {
				t.Errorf("client waited to retry %d times, want 0", len(c.sleeps))
			}

			if tt.wantOutcome != "" {
				if err != nil {
					t.Fatalf("Execute error = %v, want outcome %s", err, tt.wantOutcome)
				}
				if got != tt.wantResult {
					t.Errorf("result = %+v, want %+v", got, tt.wantResult)
				}
				return
			}

			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Execute error = %v, want %v", err, tt.wantErr)
			}
			assertOnlySentinel(t, err, tt.wantErr)
			if got != (application.ProviderResult{}) {
				t.Errorf("result = %+v, want zero value alongside an error", got)
			}
			var invalid *application.InvalidResponseError
			if !errors.As(err, &invalid) {
				t.Fatalf("error %T is not *InvalidResponseError", err)
			}
			if invalid.ProviderTransactionID != tt.wantProvTx {
				t.Errorf("ProviderTransactionID = %q, want %q", invalid.ProviderTransactionID, tt.wantProvTx)
			}
		})
	}
}

// assertOnlySentinel checks err matches want and none of the other provider
// sentinels: Execute must never see an UNKNOWN that also looks like FAILED.
func assertOnlySentinel(t *testing.T, err, want error) {
	t.Helper()
	for _, s := range []error{
		application.ErrProviderUnavailable,
		application.ErrProviderTimeout,
		application.ErrProviderInvalidResponse,
	} {
		if !errors.Is(want, s) && errors.Is(err, s) {
			t.Errorf("error %v also matches %v", err, s)
		}
	}
}

// A body over 64 KiB is rejected for its size, even when its first 64 KiB
// would be a valid approval, and whatever the HTTP status.
func TestClient_FR11_RejectsBodyOver64KiB(t *testing.T) {
	for _, status := range []int{200, 422, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			huge := approvedBody + strings.Repeat(" ", maxResponseBytes) // valid JSON, too large
			fp := newFakeProvider(t, reply(status, huge))
			c := newTestClient(t, fp.srv.URL, time.Second, nil)

			_, err := c.Execute(context.Background(), testRequest)

			if !errors.Is(err, application.ErrProviderInvalidResponse) || !errors.Is(err, errBodyTooLarge) {
				t.Fatalf("Execute error = %v, want ErrProviderInvalidResponse caused by errBodyTooLarge", err)
			}
			if n := fp.hits.Load(); n != 1 {
				t.Errorf("provider received %d requests, want 1", n)
			}
		})
	}
}

func TestClient_FR11_P01_LogsWarnOnInvalidExecutedAt(t *testing.T) {
	fp := newFakeProvider(t, reply(200, `{"transactionId":"txn-789","status":"APPROVED","balance":1.00,"executedAt":"yesterday"}`))
	c := newTestClient(t, fp.srv.URL, time.Second, nil)
	var logs bytes.Buffer
	c.logger = slog.New(slog.NewJSONHandler(&logs, nil))

	got, err := c.Execute(context.Background(), testRequest)
	if err != nil || got.Outcome != application.OutcomeApproved || !got.ExecutedAt.IsZero() {
		t.Fatalf("Execute = %+v, %v; want approval with zero ExecutedAt", got, err)
	}
	out := logs.String()
	if !strings.Contains(out, `"level":"WARN"`) || !strings.Contains(out, `"provider_transaction_id":"txn-789"`) {
		t.Errorf("want a WARN log with provider_transaction_id, got %s", out)
	}
	if strings.Contains(out, "yesterday") {
		t.Errorf("log must not copy response content: %s", out)
	}
}

func TestClient_FR11_S23_P09_DoesNotFollowRedirect(t *testing.T) {
	var redirected atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+executePath, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	})
	mux.HandleFunc("/elsewhere", func(w http.ResponseWriter, _ *http.Request) {
		redirected.Add(1)
		_, _ = io.WriteString(w, approvedBody)
	})
	fp := newFakeProvider(t, mux.ServeHTTP)
	c := newTestClient(t, fp.srv.URL, time.Second, nil)

	_, err := c.Execute(context.Background(), testRequest)

	if !errors.Is(err, application.ErrProviderInvalidResponse) {
		t.Fatalf("Execute error = %v, want ErrProviderInvalidResponse", err)
	}
	if n := redirected.Load(); n != 0 {
		t.Errorf("redirect target received %d requests, want 0", n)
	}
	if n := fp.hits.Load(); n != 1 {
		t.Errorf("provider received %d requests, want 1", n)
	}
}

// rawServer is a TCP listener whose connections are handled by handle, for
// failures httptest cannot produce (cuts, resets, 101). It counts accepts.
func rawServer(t *testing.T, handle func(net.Conn)) (string, *atomic.Int32) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	accepts := &atomic.Int32{}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepts.Add(1)
			wg.Go(func() {
				defer conn.Close()
				handle(conn)
			})
		}
	})
	return "http://" + ln.Addr().String(), accepts
}

// readRequest reads one full HTTP request, so the cut happens after sending.
func readRequest(t *testing.T, conn net.Conn) {
	t.Helper()
	req, err := http.ReadRequest(bufio.NewReader(conn))
	if err != nil {
		t.Errorf("server could not read the request: %v", err)
		return
	}
	_, _ = io.Copy(io.Discard, req.Body)
}

func TestClient_FR11_P10_TimeoutAfterConnectIsUnknown(t *testing.T) {
	tests := []struct {
		name    string
		respond http.HandlerFunc
	}{
		{
			name: "waiting for headers",
			respond: func(_ http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
			},
		},
		{
			name: "reading the body",
			respond: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"transactionId":"txn-789",`)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fp := newFakeProvider(t, tt.respond)
			c := newTestClient(t, fp.srv.URL, 150*time.Millisecond, nil)

			_, err := c.Execute(context.Background(), testRequest)

			if !errors.Is(err, application.ErrProviderTimeout) {
				t.Fatalf("Execute error = %v, want ErrProviderTimeout", err)
			}
			assertOnlySentinel(t, err, application.ErrProviderTimeout)
			if n := fp.hits.Load(); n != 1 {
				t.Errorf("provider received %d requests, want exactly 1 (no retry)", n)
			}
			if n := c.dials.Load(); n != 1 {
				t.Errorf("client dialed %d times, want 1", n)
			}
		})
	}
}

func TestClient_FR11_P10_ParentDeadlineIsRespected(t *testing.T) {
	fp := newFakeProvider(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	c := newTestClient(t, fp.srv.URL, 5*time.Second, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := c.Execute(ctx, testRequest)

	if !errors.Is(err, application.ErrProviderTimeout) {
		t.Fatalf("Execute error = %v, want ErrProviderTimeout", err)
	}
}

func TestClient_FR11_S21_P11_ConnectionCutAfterSendIsUnknown(t *testing.T) {
	tests := []struct {
		name   string
		handle func(t *testing.T, conn net.Conn)
	}{
		{
			name:   "EOF before any response",
			handle: func(t *testing.T, conn net.Conn) { readRequest(t, conn) },
		},
		{
			name: "reset before any response",
			handle: func(t *testing.T, conn net.Conn) {
				readRequest(t, conn)
				_ = conn.(*net.TCPConn).SetLinger(0) // close with RST
			},
		},
		{
			name: "EOF in the middle of the body",
			handle: func(t *testing.T, conn net.Conn) {
				readRequest(t, conn)
				_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 200\r\n\r\n"+`{"transactionId":"txn-789",`)
			},
		},
		{
			name: "garbage instead of HTTP",
			handle: func(t *testing.T, conn net.Conn) {
				readRequest(t, conn)
				_, _ = io.WriteString(conn, "NOT HTTP\r\n\r\n")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url, accepts := rawServer(t, func(conn net.Conn) { tt.handle(t, conn) })
			c := newTestClient(t, url, time.Second, nil)

			_, err := c.Execute(context.Background(), testRequest)

			if !errors.Is(err, application.ErrProviderInvalidResponse) {
				t.Fatalf("Execute error = %v, want ErrProviderInvalidResponse", err)
			}
			assertOnlySentinel(t, err, application.ErrProviderInvalidResponse)
			if n := accepts.Load(); n != 1 {
				t.Errorf("server accepted %d connections, want exactly 1 (no retry)", n)
			}
			if len(c.sleeps) != 0 {
				t.Errorf("client waited to retry %d times, want 0", len(c.sleeps))
			}
		})
	}
}

// A 101 is a final 1xx answer; the client must classify it without reading a
// body that would never end.
func TestClient_FR11_P09_InformationalStatusIsUnknown(t *testing.T) {
	url, accepts := rawServer(t, func(conn net.Conn) {
		readRequest(t, conn)
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n")
		_, _ = conn.Read(make([]byte, 1)) // keep the connection open until the client closes it
	})
	c := newTestClient(t, url, 2*time.Second, nil)

	_, err := c.Execute(context.Background(), testRequest)

	if !errors.Is(err, application.ErrProviderInvalidResponse) {
		t.Fatalf("Execute error = %v, want ErrProviderInvalidResponse", err)
	}
	if n := accepts.Load(); n != 1 {
		t.Errorf("server accepted %d connections, want 1", n)
	}
}

// closedAddr returns a local address with nothing listening on it.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestClient_FR11_P12_ConnectionRefusedIsRetriedThenUnavailable(t *testing.T) {
	c := newTestClient(t, "http://"+closedAddr(t), time.Second, nil)

	_, err := c.Execute(context.Background(), testRequest)

	if !errors.Is(err, application.ErrProviderUnavailable) {
		t.Fatalf("Execute error = %v, want ErrProviderUnavailable", err)
	}
	assertOnlySentinel(t, err, application.ErrProviderUnavailable)
	if n := c.dials.Load(); n != 2 {
		t.Errorf("client dialed %d times, want 2 (1 attempt + 1 retry)", n)
	}
	if len(c.sleeps) != 1 {
		t.Fatalf("client waited %d times before retrying, want 1", len(c.sleeps))
	}
}

// The connect timeout is also a net.Error with Timeout() == true; it must be
// classified as "never sent" (FAILED) before the generic timeout rule.
func TestClient_FR11_S22_P12_ConnectTimeoutIsUnavailableNotTimeout(t *testing.T) {
	fp := newFakeProvider(t, reply(200, approvedBody))
	instant := (&net.Dialer{Timeout: time.Nanosecond}).DialContext
	c := newTestClient(t, fp.srv.URL, time.Second, instant)

	_, err := c.Execute(context.Background(), testRequest)

	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("precondition: want an underlying net timeout, got %v", err)
	}
	if !errors.Is(err, application.ErrProviderUnavailable) {
		t.Fatalf("Execute error = %v, want ErrProviderUnavailable", err)
	}
	assertOnlySentinel(t, err, application.ErrProviderUnavailable)
	if n := fp.hits.Load(); n != 0 {
		t.Errorf("provider received %d requests, want 0", n)
	}
	if n := c.dials.Load(); n != 2 {
		t.Errorf("client dialed %d times, want 2", n)
	}
}

// A provider certificate the client cannot verify (unknown authority,
// expired, wrong host) is rejected by the client inside the TLS handshake,
// before a single byte of the request is written: certainly never sent, so
// FAILED like any other connection error, not UNKNOWN.
func TestClient_FR11_P12_UnverifiableCertificateIsUnavailable(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	// The server logs the handshake the client aborts; keep the output clean.
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	t.Cleanup(srv.Close)
	c := newTestClient(t, srv.URL, time.Second, nil)

	_, err := c.Execute(context.Background(), testRequest)

	var certErr *tls.CertificateVerificationError
	if !errors.As(err, &certErr) {
		t.Fatalf("precondition: want an underlying certificate verification error, got %v", err)
	}
	if !errors.Is(err, application.ErrProviderUnavailable) {
		t.Fatalf("Execute error = %v, want ErrProviderUnavailable", err)
	}
	assertOnlySentinel(t, err, application.ErrProviderUnavailable)
	if n := hits.Load(); n != 0 {
		t.Errorf("provider handled %d requests, want 0", n)
	}
	// Not retried: it would fail the same way, and the handshake before it
	// is not bounded by DialTimeout, which WorstCase assumes of a retried try.
	if n := c.dials.Load(); n != 1 {
		t.Errorf("client dialed %d times, want 1 (no retry)", n)
	}
}

// Only the client's own certificate check proves nothing was sent. A
// handshake that never finishes is a timeout once connected, as uncertain as
// any other: it stays UNKNOWN and is not retried.
func TestClient_FR11_P10_TLSHandshakeTimeoutIsUnknown(t *testing.T) {
	url, accepts := rawServer(t, func(conn net.Conn) {
		// Read the ClientHello and never answer it.
		_, _ = io.Copy(io.Discard, conn)
	})
	c := newTestClient(t, strings.Replace(url, "http://", "https://", 1), 150*time.Millisecond, nil)

	_, err := c.Execute(context.Background(), testRequest)

	if !errors.Is(err, application.ErrProviderTimeout) {
		t.Fatalf("Execute error = %v, want ErrProviderTimeout", err)
	}
	assertOnlySentinel(t, err, application.ErrProviderTimeout)
	if n := accepts.Load(); n != 1 {
		t.Errorf("server accepted %d connections, want 1 (no retry)", n)
	}
}

func TestClient_FR11_P12_RetryAfterConnectionErrorSucceeds(t *testing.T) {
	fp := newFakeProvider(t, reply(200, approvedBody))
	var calls atomic.Int32
	direct := (&net.Dialer{Timeout: DialTimeout}).DialContext
	flaky := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if calls.Add(1) == 1 {
			return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("connection refused")}
		}
		return direct(ctx, network, addr)
	}
	c := newTestClient(t, fp.srv.URL, time.Second, flaky)

	got, err := c.Execute(context.Background(), testRequest)

	if err != nil || got.Outcome != application.OutcomeApproved {
		t.Fatalf("Execute = %+v, %v; want approval on the retry", got, err)
	}
	if n := fp.hits.Load(); n != 1 {
		t.Errorf("provider received %d requests, want 1", n)
	}
	if len(c.sleeps) != 1 {
		t.Errorf("client waited %d times, want 1", len(c.sleeps))
	}
}

func TestClient_NFR02_RetriesAtMostMaxRetries(t *testing.T) {
	for _, maxRetries := range []int{0, 1, 3} {
		t.Run(fmt.Sprintf("max %d", maxRetries), func(t *testing.T) {
			c := newTestClient(t, "http://"+closedAddr(t), time.Second, nil)
			c.maxRetries = maxRetries

			_, err := c.Execute(context.Background(), testRequest)

			if !errors.Is(err, application.ErrProviderUnavailable) {
				t.Fatalf("Execute error = %v, want ErrProviderUnavailable", err)
			}
			if got, want := int(c.dials.Load()), maxRetries+1; got != want {
				t.Errorf("dials = %d, want %d", got, want)
			}
			if len(c.sleeps) != maxRetries {
				t.Errorf("waits = %d, want %d", len(c.sleeps), maxRetries)
			}
		})
	}
}

func TestClient_NFR02_BackoffHasJitter(t *testing.T) {
	c := newTestClient(t, "http://"+closedAddr(t), time.Second, nil)
	c.maxRetries = 2
	jitters := []time.Duration{0, retryBackoff - 1}
	c.jitter = func(limit time.Duration) time.Duration {
		if limit != retryBackoff {
			t.Errorf("jitter limit = %v, want %v", limit, retryBackoff)
		}
		j := jitters[0]
		jitters = jitters[1:]
		return j
	}

	_, _ = c.Execute(context.Background(), testRequest)

	want := []time.Duration{retryBackoff / 2, retryBackoff/2 + retryBackoff - 1}
	if !slices.Equal(c.sleeps, want) {
		t.Errorf("waits = %v, want %v", c.sleeps, want)
	}
}

func TestClient_NFR02_RandomJitterStaysInRange(t *testing.T) {
	for range 1000 {
		if j := randomJitter(retryBackoff); j < 0 || j >= retryBackoff {
			t.Fatalf("randomJitter(%v) = %v, want [0, %v)", retryBackoff, j, retryBackoff)
		}
	}
}

func TestClient_NFR02_BackoffStopsWhenContextEnds(t *testing.T) {
	c := newTestClient(t, "http://"+closedAddr(t), time.Second, nil)
	c.sleep = sleepContext // the real wait
	c.jitter = func(time.Duration) time.Duration { return time.Hour }
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := c.Execute(ctx, testRequest)

	if !errors.Is(err, application.ErrProviderUnavailable) {
		t.Fatalf("Execute error = %v, want ErrProviderUnavailable", err)
	}
	if n := c.dials.Load(); n != 1 {
		t.Errorf("dials = %d, want 1 (no retry after the deadline)", n)
	}
}

func TestClient_NFR02_DefaultsAreTheSpecValues(t *testing.T) {
	if DialTimeout != time.Second {
		t.Errorf("DialTimeout = %v, want 1s", DialTimeout)
	}
	if maxResponseBytes != 64<<10 {
		t.Errorf("maxResponseBytes = %d, want 64 KiB", maxResponseBytes)
	}
	if retryBackoff != 50*time.Millisecond {
		t.Errorf("retryBackoff = %v, want 50ms", retryBackoff)
	}

	c, err := NewClient(Config{BaseURL: "http://provider:8080", Timeout: 3 * time.Second, MaxRetries: 1})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if c.http.CheckRedirect == nil {
		t.Fatal("CheckRedirect is nil: redirects would be followed")
	}
	if err := c.http.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Errorf("CheckRedirect = %v, want http.ErrUseLastResponse", err)
	}
	if c.http.Timeout != 0 {
		t.Errorf("http.Client.Timeout = %v; the per-attempt timeout lives in the context", c.http.Timeout)
	}
	tr, ok := c.http.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport is %T, want *http.Transport", c.http.Transport)
	}
	if tr.Proxy != nil {
		t.Error("transport uses a proxy; the provider is called directly")
	}
	if c.endpoint != "http://provider:8080"+executePath {
		t.Errorf("endpoint = %q", c.endpoint)
	}
}

func TestNewClient_NFR02_RejectsInvalidConfig(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
	}{
		{"empty base URL", Config{Timeout: time.Second}},
		{"relative base URL", Config{BaseURL: "provider:8080", Timeout: time.Second}},
		{"unsupported scheme", Config{BaseURL: "ftp://provider", Timeout: time.Second}},
		{"base URL with query", Config{BaseURL: "http://provider?x=1", Timeout: time.Second}},
		{"zero timeout", Config{BaseURL: "http://provider"}},
		{"negative retries", Config{BaseURL: "http://provider", Timeout: time.Second, MaxRetries: -1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := NewClient(tt.cfg); err == nil {
				t.Error("NewClient error = nil, want an error")
			}
		})
	}
}

// The client is an application.ProviderGateway.
var _ application.ProviderGateway = (*Client)(nil)

// WorstCase is what main checks against the server's WriteTimeout (H-02),
// so it must follow the real retry rule: only a dial error is retried, so a
// retried attempt lasts at most the dial timeout (or the per-attempt
// timeout, if shorter) plus the longest backoff (25 ms + jitter < 50 ms).
func TestWorstCase_NFR04_FollowsTheConnectionOnlyRetry(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration
		retries int
		want    time.Duration
	}{
		{name: "no retries", timeout: 3 * time.Second, retries: 0, want: 3 * time.Second},
		{name: "plan defaults", timeout: 3 * time.Second, retries: 1, want: 4075 * time.Millisecond},
		{name: "two retries", timeout: 3 * time.Second, retries: 2, want: 5150 * time.Millisecond},
		{name: "attempt shorter than the dial timeout", timeout: 500 * time.Millisecond, retries: 1, want: 1075 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := WorstCase(tt.timeout, tt.retries); got != tt.want {
				t.Errorf("WorstCase(%v, %d) = %v, want %v", tt.timeout, tt.retries, got, tt.want)
			}
		})
	}
}
