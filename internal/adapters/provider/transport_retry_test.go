package provider

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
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
// These tests pin the invariant on the transport newClient builds: a request
// whose outcome is uncertain is never sent again, and they show the exact
// condition (the idempotency headers) that would break it.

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

// Characterizes the hazard on the same Transport: with no idempotency header
// a POST is not resent; with either header net/http treats it as replayable
// and delivers it a second time on a new connection, hiding the cut.
// If the provider ever gains an idempotency key, sending it requires
// disabling this retry first (e.g. a body without GetBody), or this test and
// TestClient_M04_NFR02_TransportNeverResendsAnUncertainPOST will tell.
func TestTransport_M04_IdempotencyHeadersMakeNetHTTPResendPOST(t *testing.T) {
	tests := []struct {
		name          string
		header        string // "" sends none
		wantDelivered int32  // copies of the cut request the provider got
	}{
		{"no idempotency header", "", 1},
		{"Idempotency-Key", "Idempotency-Key", 2},
		{"X-Idempotency-Key", "X-Idempotency-Key", 2},
		{"lowercase key is canonicalized", "idempotency-key", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &keepAliveProvider{cut: func(n int32) bool { return n == 2 }}
			url, _ := rawServer(t, p.handle)
			c := newTestClient(t, url, time.Second, nil)
			warmUp(t, c)

			// Built like attempt does: bytes.Reader, so GetBody is set.
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, c.endpoint, bytes.NewReader([]byte(`{}`)))
			if err != nil {
				t.Fatal(err)
			}
			if tt.header != "" {
				req.Header.Set(tt.header, "key-1")
			}
			resp, err := c.http.Do(req)
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}

			if got := p.delivered.Load() - 1; got != tt.wantDelivered {
				t.Fatalf("provider received the POST %d times, want %d", got, tt.wantDelivered)
			}
			if resent := tt.wantDelivered > 1; resent != (err == nil) {
				t.Errorf("Do error = %v; a resend hides the cut, otherwise the caller sees it", err)
			}
		})
	}
}

// errInjectedWrite simulates a write that fails on the client side.
var errInjectedWrite = errors.New("injected write failure")

// flakyConn fails its next Write when armed: with "zero" nothing reaches the
// socket, with "partial" half of the bytes do.
type flakyConn struct {
	net.Conn
	mode atomic.Value // string: "", "zero" or "partial"
}

func (c *flakyConn) Write(b []byte) (int, error) {
	mode, _ := c.mode.Swap("").(string)
	switch mode {
	case "zero":
		return 0, errInjectedWrite
	case "partial":
		n, _ := c.Conn.Write(b[:len(b)/2])
		return n, errInjectedWrite
	}
	return c.Conn.Write(b)
}

// The one retry net/http does on a POST: the write failed before a single
// byte reached the reused connection. The provider gets it exactly once, so
// it is safe. If a single byte left, it is not retried and is UNKNOWN.
func TestClient_M04_NFR02_TransportRetriesPOSTOnlyIfNothingWasWritten(t *testing.T) {
	tests := []struct {
		mode          string
		wantErr       error // nil: the internal retry delivered it
		wantDelivered int32 // complete copies the provider read
		wantDials     int32
	}{
		{"zero", nil, 1, 2},
		{"partial", application.ErrProviderInvalidResponse, 0, 1},
	}
	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			p := &keepAliveProvider{cut: func(int32) bool { return false }}
			url, _ := rawServer(t, p.handle)
			var (
				mu    sync.Mutex
				conns []*flakyConn
			)
			dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, err := (&net.Dialer{Timeout: DialTimeout}).DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				fc := &flakyConn{Conn: conn}
				mu.Lock()
				conns = append(conns, fc)
				mu.Unlock()
				return fc, nil
			}
			c := newTestClient(t, url, time.Second, dial)
			warmUp(t, c)
			mu.Lock()
			conns[0].mode.Store(tt.mode)
			mu.Unlock()

			_, err := c.Execute(context.Background(), testRequest)

			switch {
			case tt.wantErr == nil && err != nil:
				t.Fatalf("Execute error = %v, want the transport's retry to deliver it", err)
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Execute error = %v, want %v", err, tt.wantErr)
				}
				assertOnlySentinel(t, err, tt.wantErr)
			}
			if got := p.delivered.Load() - 1; got != tt.wantDelivered {
				t.Errorf("provider received %d complete copies, want %d", got, tt.wantDelivered)
			}
			if n := c.dials.Load(); n != tt.wantDials {
				t.Errorf("dials = %d, want %d", n, tt.wantDials)
			}
			// The retry was the Transport's, not ours: no backoff wait.
			if len(c.sleeps) != 0 {
				t.Errorf("client waited to retry %d times, want 0", len(c.sleeps))
			}
		})
	}
}
