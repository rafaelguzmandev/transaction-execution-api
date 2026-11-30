//go:build integration

package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// syncBuffer is a bytes.Buffer safe for the concurrent writes of the logger.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startPostgres(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx, "postgres:17-alpine",
		tcpostgres.WithDatabase("transactions"),
		tcpostgres.WithUsername("app"),
		tcpostgres.WithPassword("app"),
		tcpostgres.BasicWaitStrategies(),
	)
	if err != nil {
		t.Fatalf("start postgres container: %v", err)
	}
	t.Cleanup(func() {
		if err := testcontainers.TerminateContainer(ctr); err != nil {
			t.Logf("terminate postgres container: %v", err)
		}
	})
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("connection string: %v", err)
	}
	return dsn
}

// freeAddr returns a loopback address that was free a moment ago. run
// listens by itself, so the test has to know the port beforehand.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln := listen(t)
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close probe listener: %v", err)
	}
	return addr
}

// S-25 end to end: real wiring, real PostgreSQL and a provider that answers
// only after SIGTERM. The row must be persisted through the pool, so the
// pool can only have been closed after the in-flight request finished.
func TestRun_S25_SigtermDuringProviderCallPersistsTheRow(t *testing.T) {
	dsn := startPostgres(t)

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(started) })
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"transactionId":"txn-789","status":"APPROVED","balance":5500.00,"executedAt":"2025-03-15T10:30:00Z"}`))
	}))
	defer prov.Close()

	addr := freeAddr(t)
	url := "http://" + addr
	vars := map[string]string{
		"HTTP_ADDR":         addr,
		"DATABASE_URL":      dsn,
		"PROVIDER_BASE_URL": prov.URL,
		"SHUTDOWN_TIMEOUT":  "16s",
	}

	ctx, sigterm := context.WithCancel(context.Background())
	defer sigterm()
	logs := &syncBuffer{}
	ran := make(chan error, 1)
	go func() { ran <- run(ctx, func() {}, env(vars), logs) }()

	client := &http.Client{Timeout: 5 * time.Second}
	eventually(t, "GET /readyz = 200", func() bool {
		resp, err := client.Get(url + "/readyz") //nolint:noctx // test probe bounded by the client timeout.
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})

	inFlight := post(client, url)
	waitFor(t, "the provider call", started)
	sigterm()

	eventually(t, "the listener to close", func() bool {
		conn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", addr)
		if err == nil {
			_ = conn.Close()
			return false
		}
		return true
	})
	close(release)

	res := <-inFlight
	if res.err != nil {
		t.Fatalf("in-flight request failed: %v\nlogs:\n%s", res.err, logs.String())
	}
	if res.status != http.StatusCreated || !strings.Contains(res.body, `"status":"EXECUTED"`) {
		t.Fatalf("in-flight request = %d %s, want 201 EXECUTED\nlogs:\n%s", res.status, res.body, logs.String())
	}

	select {
	case err := <-ran:
		if err != nil {
			t.Fatalf("run: %v\nlogs:\n%s", err, logs.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after the shutdown")
	}

	// The pool is closed only after the HTTP shutdown completed.
	out := logs.String()
	done, closed := strings.Index(out, `"shutdown complete"`), strings.Index(out, `"database pool closed"`)
	if done < 0 || closed < 0 || closed < done {
		t.Errorf("want \"shutdown complete\" before \"database pool closed\"; logs:\n%s", out)
	}

	// The row is in the database.
	check, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open check pool: %v", err)
	}
	defer check.Close()
	var status, providerID string
	err = check.QueryRow(context.Background(),
		`SELECT status, provider_transaction_id FROM transactions WHERE account_id = 'acc-123456'`).Scan(&status, &providerID)
	if err != nil {
		t.Fatalf("query persisted row: %v", err)
	}
	if status != "EXECUTED" || providerID != "txn-789" {
		t.Errorf("row = (%s, %s), want (EXECUTED, txn-789)", status, providerID)
	}
}
