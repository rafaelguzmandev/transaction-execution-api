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

// M-04. net/http's Transport retries some requests on its own, below our
// client (go1.26 net/http/transport.go, shouldRetryRequest). It only does it
// on a reused keep-alive connection, and only when either:
//   - nothing was written to the connection (nothingWrittenError) and the
//     body can be rewound: safe, the provider cannot have seen it; or
//   - the request is "replayable" (GET/HEAD/OPTIONS/TRACE, or any request
//     carrying an Idempotency-Key or X-Idempotency-Key header) and the
//     connection broke before the first response byte. For a POST that is a
//     second delivery of a request the provider may have executed.
//
// The test below pins the invariant on the transport newClient builds: a
// request whose outcome is uncertain is never sent again. It is why the
// client must never send an idempotency header to the provider.

// keepAliveProvider is a raw HTTP/1.1 server that keeps connections open and
// counts every complete request it reads, across connections. When cut(n)
// is true for the n-th request, it closes the connection after reading it,
// without answering: the request arrived, the answer never left.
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

// The invariant through the real client: the provider receives the request
// on a reused connection and closes it without answering (P-11). The outcome
// is UNKNOWN and the request reached the provider exactly once.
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
	// One dial and one accept: the request went over the reused connection,
	// so this is the path where the Transport could have retried, and it
	// did not open another one.
	if d, a := c.dials.Load(), accepts.Load(); d != 1 || a != 1 {
		t.Errorf("dials = %d, accepts = %d, want 1 and 1", d, a)
	}
}
