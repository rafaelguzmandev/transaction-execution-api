package provider

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
)

// M-04: net/http's Transport may resend a request on a reused connection
// (e.g. with an Idempotency-Key header). An uncertain POST must never be resent.

// keepAliveProvider keeps connections open, counts requests and, when cut(n),
// closes the connection after reading the n-th one without answering.
type keepAliveProvider struct {
	delivered atomic.Int32
	cut       func(n int32) bool
}

func (p *keepAliveProvider) handle(conn net.Conn) {
	br := bufio.NewReader(conn)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return // EOF, or a partial request the client failed to send
		}
		_, _ = io.Copy(io.Discard, req.Body)
		if p.cut(p.delivered.Add(1)) {
			return
		}
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(approvedBody), approvedBody)
	}
}

// warmUp sends one successful request so the next one reuses its connection:
// the Transport never retries on a fresh connection.
func warmUp(t *testing.T, c *testClient) {
	t.Helper()
	if _, err := c.Execute(context.Background(), testRequest); err != nil {
		t.Fatalf("warm-up Execute: %v", err)
	}
	if n := c.dials.Load(); n != 1 {
		t.Fatalf("dials after warm-up = %d, want 1", n)
	}
}

// P-11 on a reused connection: UNKNOWN, and the provider saw it exactly once.
func TestClient_M04_NFR02_TransportNeverResendsAnUncertainPOST(t *testing.T) {
	p := &keepAliveProvider{cut: func(n int32) bool { return n == 2 }}
	url, accepts := rawServer(t, p.handle)
	c := newTestClient(t, url, time.Second, nil)
	warmUp(t, c)

	_, err := c.Execute(context.Background(), testRequest)

	if !errors.Is(err, application.ErrProviderInvalidResponse) {
		t.Fatalf("Execute error = %v, want ErrProviderInvalidResponse (UNKNOWN)", err)
	}
	assertOnlySentinel(t, err, application.ErrProviderInvalidResponse)
	if n := p.delivered.Load(); n != 2 {
		t.Errorf("provider received %d requests, want 2 (warm-up + one delivery, no resend)", n)
	}
	// One dial and one accept: no second connection was opened.
	if d, a := c.dials.Load(), accepts.Load(); d != 1 || a != 1 {
		t.Errorf("dials = %d, accepts = %d, want 1 and 1", d, a)
	}
}
