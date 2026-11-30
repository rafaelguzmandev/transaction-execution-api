package httpapi

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// fakePinger answers Ping with err and remembers the deadline it was given.
type fakePinger struct {
	calls       int
	err         error
	hadDeadline bool
	deadline    time.Time
}

func (f *fakePinger) Ping(ctx context.Context) error {
	f.calls++
	f.deadline, f.hadDeadline = ctx.Deadline()
	return f.err
}

func TestLiveness_NFR03_OKWithoutTouchingDependencies(t *testing.T) {
	rec := httptest.NewRecorder()
	Liveness(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

func TestReadiness_NFR03(t *testing.T) {
	tests := []struct {
		name       string
		pingErr    error
		wantStatus int
		wantLog    bool
	}{
		{name: "database reachable", wantStatus: http.StatusOK},
		{name: "database unreachable", pingErr: errors.New("dial tcp 10.0.0.1:5432: connection refused"), wantStatus: http.StatusServiceUnavailable, wantLog: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := &fakePinger{err: tt.pingErr}
			logs := &bytes.Buffer{}
			h := Readiness(db, 500*time.Millisecond, slog.New(slog.NewJSONHandler(logs, nil)))

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))

			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			if db.calls != 1 {
				t.Fatalf("Ping calls = %d, want 1", db.calls)
			}
			// The internal error goes to the logs, never to the probe's body.
			if body := rec.Body.String(); body != "" {
				t.Errorf("body = %q, want empty", body)
			}
			if got := logs.String() != ""; got != tt.wantLog {
				t.Errorf("logged = %v, want %v (logs: %s)", got, tt.wantLog, logs.String())
			}
		})
	}
}

func TestReadiness_NFR03_BoundsThePingWithTheTimeout(t *testing.T) {
	const timeout = 500 * time.Millisecond
	db := &fakePinger{}
	h := Readiness(db, timeout, nil)

	before := time.Now() //nolint:forbidigo // test-only reference points around the request.
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
	after := time.Now() //nolint:forbidigo // see above.

	if !db.hadDeadline {
		t.Fatal("Ping got a context without deadline")
	}
	// The deadline was set during the request, timeout after its start.
	if db.deadline.Before(before.Add(timeout)) || db.deadline.After(after.Add(timeout)) {
		t.Errorf("ping deadline %v not within [%v, %v]", db.deadline, before.Add(timeout), after.Add(timeout))
	}
}
