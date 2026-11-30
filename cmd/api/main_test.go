package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// blockingProvider approves every request, but only once release is closed.
// started is closed when the first request arrives.
type blockingProvider struct {
	started   chan struct{}
	release   chan struct{}
	startOnce sync.Once
}

func newBlockingProvider() *blockingProvider {
	return &blockingProvider{started: make(chan struct{}), release: make(chan struct{})}
}

func (p *blockingProvider) Execute(context.Context, application.ProviderRequest) (application.ProviderResult, error) {
	p.startOnce.Do(func() { close(p.started) })
	<-p.release
	return application.ProviderResult{
		Outcome:       application.OutcomeApproved,
		TransactionID: "prov-1",
		Balance:       domain.Money(150_000),
	}, nil
}

// memRepo is an in-memory repository that records saved transactions.
type memRepo struct {
	mu    sync.Mutex
	saved []domain.Transaction
}

func (r *memRepo) Save(_ context.Context, tx domain.Transaction) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.saved = append(r.saved, tx)
	return nil
}

func (r *memRepo) List(context.Context, application.ListFilter, application.Page) ([]domain.Transaction, error) {
	return nil, nil
}

func (r *memRepo) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.saved)
}

type fixedID struct{}

func (fixedID) NewID() string { return "01900000-0000-7000-8000-000000000001" }

type pinger struct{ err error }

func (p pinger) Ping(context.Context) error { return p.err }

// testApp is the real handler of the service wired to in-memory fakes.
type testApp struct {
	provider *blockingProvider
	repo     *memRepo
	handler  http.Handler
}

func newTestApp(db pinger) *testApp {
	a := &testApp{provider: newBlockingProvider(), repo: &memRepo{}}
	logger := slog.New(slog.DiscardHandler)
	exec := application.NewExecute(a.provider, a.repo, systemClock{}, fixedID{}, domain.DefaultPolicy(), 5*time.Second)
	list := application.NewList(a.repo, application.ListTimeout)
	a.handler = newHandler(exec, list, db, systemClock{}, logger)
	return a
}

const approvedRequestBody = `{"accountId":"acc-123456","type":"CREDIT","amount":1500.00,"currency":"MXN","description":"Transferencia recibida"}`

// postResult is the outcome of a request made in the background.
type postResult struct {
	status int
	body   string
	err    error
}

func post(client *http.Client, url string) <-chan postResult {
	out := make(chan postResult, 1)
	go func() {
		resp, err := client.Post(url+"/transactions", "application/json", strings.NewReader(approvedRequestBody)) //nolint:noctx // test request; the server under test bounds it.
		if err != nil {
			out <- postResult{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		out <- postResult{status: resp.StatusCode, body: string(body), err: err}
	}()
	return out
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return ln
}

// waitFor fails the test if ch is not closed within 2 s, so a broken
// wiring fails fast instead of hanging the suite.
func waitFor(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// eventually polls cond until it holds or 2 s pass.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(2 * time.Second)
	for !cond() {
		select {
		case <-tick.C:
		case <-timeout:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// S-25: SIGTERM arrives while the provider call is in flight. The server
// stops accepting connections, the request still finishes and its row is
// persisted, and only then does serve return, which is when run closes the
// pool.
func TestServe_S25_ShutdownWaitsForInFlightTransaction(t *testing.T) {
	app := newTestApp(pinger{})
	ln := listen(t)
	addr := ln.Addr().String()
	url := "http://" + addr
	logger := slog.New(slog.DiscardHandler)

	ctx, sigterm := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, newServer(app.handler), ln, 5*time.Second, func() {}, logger) }()

	// A dedicated client: no idle connection is reused by the probe below.
	inFlight := post(&http.Client{}, url)
	waitFor(t, "the provider call", app.provider.started)

	sigterm() // simulated SIGTERM / SIGINT

	// 1. New connections are refused once shutdown has begun.
	eventually(t, "the listener to close", func() bool {
		conn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", addr)
		if err == nil {
			_ = conn.Close()
			return false
		}
		return true
	})

	// 2. serve is still waiting for the handler, so the pool is still open.
	select {
	case err := <-served:
		t.Fatalf("serve returned %v while a transaction was in flight", err)
	default:
	}
	if n := app.repo.count(); n != 0 {
		t.Fatalf("saved %d rows before the provider answered", n)
	}

	// 3. The provider answers: the request completes and is persisted.
	close(app.provider.release)
	res := <-inFlight
	if res.err != nil {
		t.Fatalf("in-flight request failed: %v", res.err)
	}
	if res.status != http.StatusCreated || !strings.Contains(res.body, `"status":"EXECUTED"`) {
		t.Fatalf("in-flight request = %d %s, want 201 EXECUTED", res.status, res.body)
	}

	// 4. Only now serve returns, cleanly, after the row was saved.
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serve did not return after the in-flight request finished")
	}
	if n := app.repo.count(); n != 1 {
		t.Errorf("saved %d rows, want 1", n)
	}
}

// A handler that outlives SHUTDOWN_TIMEOUT must not be hidden: serve
// returns an error (logged by main as ERROR) instead of a clean exit.
func TestServe_S25_ReportsShutdownTimeout(t *testing.T) {
	app := newTestApp(pinger{})
	ln := listen(t)
	url := "http://" + ln.Addr().String()

	ctx, sigterm := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, newServer(app.handler), ln, 50*time.Millisecond, func() {}, slog.New(slog.DiscardHandler))
	}()

	inFlight := post(&http.Client{}, url)
	waitFor(t, "the provider call", app.provider.started)
	sigterm()

	select {
	case err := <-served:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("serve error = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serve ignored the shutdown timeout")
	}

	close(app.provider.release)
	<-inFlight // the forced close may or may not reach this response
}

// A listener that fails is a startup error, returned without a signal.
func TestServe_ReturnsServeErrors(t *testing.T) {
	ln := listen(t)
	_ = ln.Close()

	err := serve(context.Background(), newServer(http.NotFoundHandler()), ln, time.Second, func() {}, slog.New(slog.DiscardHandler))
	if err == nil {
		t.Fatal("serve succeeded on a closed listener, want error")
	}
}

// L-01: serve restores the default signal handling as soon as the shutdown
// starts, so a second SIGTERM kills a shutdown that hangs.
func TestServe_L01_StopsSignalHandlingWhenShutdownStarts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stops atomic.Int32

	err := serve(ctx, newServer(http.NotFoundHandler()), listen(t), time.Second,
		func() { stops.Add(1) }, slog.New(slog.DiscardHandler))

	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if n := stops.Load(); n != 1 {
		t.Errorf("stopSignals called %d times, want 1", n)
	}
}

func TestNewServer_NFR04_Timeouts(t *testing.T) {
	srv := newServer(http.NotFoundHandler())

	got := []time.Duration{srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout}
	want := []time.Duration{5 * time.Second, 5 * time.Second, 15 * time.Second, 60 * time.Second}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("timeouts (header, read, write, idle) = %v, want %v", got, want)
			break
		}
	}
}

func TestNewHandler_NFR03_Routes(t *testing.T) {
	down := errors.New("database down")
	tests := []struct {
		name   string
		db     pinger
		method string
		path   string
		want   int
	}{
		{name: "healthz does not need the database", db: pinger{err: down}, method: http.MethodGet, path: "/healthz", want: http.StatusOK},
		{name: "readyz with database", method: http.MethodGet, path: "/readyz", want: http.StatusOK},
		{name: "readyz without database", db: pinger{err: down}, method: http.MethodGet, path: "/readyz", want: http.StatusServiceUnavailable},
		{name: "list transactions", method: http.MethodGet, path: "/transactions", want: http.StatusOK},
		{name: "wrong method on health", method: http.MethodPost, path: "/healthz", want: http.StatusMethodNotAllowed},
		{name: "unknown path", method: http.MethodGet, path: "/nope", want: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := newTestApp(tt.db)
			rec := httptest.NewRecorder()
			app.handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), tt.method, tt.path, nil))
			if rec.Code != tt.want {
				t.Errorf("%s %s = %d, want %d", tt.method, tt.path, rec.Code, tt.want)
			}
			// E-07: every response, probes and 404s included, has an id.
			if rec.Header().Get("X-Request-Id") == "" {
				t.Errorf("%s %s has no X-Request-Id", tt.method, tt.path)
			}
		})
	}
}

// E-07: an incoming id is kept as-is on every route, the API included,
// where the middleware runs twice (here and inside httpapi.New).
func TestNewHandler_NFR03_KeepsTheIncomingRequestID(t *testing.T) {
	for _, path := range []string{"/healthz", "/readyz", "/transactions", "/nope"} {
		t.Run(path, func(t *testing.T) {
			app := newTestApp(pinger{})
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			req.Header.Set("X-Request-Id", "req-42")
			rec := httptest.NewRecorder()

			app.handler.ServeHTTP(rec, req)

			if got := rec.Header().Get("X-Request-Id"); got != "req-42" {
				t.Errorf("X-Request-Id = %q, want the incoming req-42", got)
			}
		})
	}
}

// ADR-0005: pgx has no connect timeout by default, so a database that
// swallows the SYN would spend the whole SaveDeadline on the first INSERT
// and leave no time to retry. A connect_timeout in DATABASE_URL still wins.
func TestOpenPool_NFR02_BoundsConnecting(t *testing.T) {
	tests := []struct {
		name string
		dsn  string
		want time.Duration
	}{
		{name: "default", dsn: "postgres://app@127.0.0.1:1/transactions", want: time.Second},
		{name: "from DATABASE_URL", dsn: "postgres://app@127.0.0.1:1/transactions?connect_timeout=3", want: 3 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The pool connects lazily: nothing listens on port 1.
			pool, err := openPool(t.Context(), config{DatabaseURL: tt.dsn, DBMaxConns: 2})
			if err != nil {
				t.Fatalf("openPool: %v", err)
			}
			defer pool.Close()
			if got := pool.Config().ConnConfig.ConnectTimeout; got != tt.want {
				t.Errorf("ConnectTimeout = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestUUIDv7Generator_IDsAreVersion7AndUnique(t *testing.T) {
	var gen uuidV7Generator
	seen := make(map[string]bool)
	for range 100 {
		id := gen.NewID()
		// xxxxxxxx-xxxx-7xxx-…: the 15th character is the version.
		if len(id) != 36 || id[14] != '7' {
			t.Fatalf("id %q is not a UUIDv7", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
}

func TestSystemClock_ReturnsUTC(t *testing.T) {
	if loc := (systemClock{}).Now().Location(); loc != time.UTC {
		t.Errorf("location = %v, want UTC", loc)
	}
}

// Startup fails fast, with the variable names, when the config is invalid.
func TestRun_RejectsInvalidConfigBeforeTouchingDependencies(t *testing.T) {
	err := run(context.Background(), func() {}, env(map[string]string{}), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Fatalf("run error = %v, want a DATABASE_URL error", err)
	}
}
