//go:build integration

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// c01Provider answers like the WireMock mappings, choosing the scenario by
// accountId, and counts the calls it receives per accountId.
type c01Provider struct {
	mu   sync.Mutex
	hits map[string]int
}

// c01Answers maps an accountId to the provider answer it gets. Every other
// accountId is approved.
var c01Answers = map[string]struct {
	status int
	body   string
}{
	"acc-c01-txid":    {200, `{"transactionId":"txn\u0000789","status":"APPROVED","balance":5500.00,"executedAt":"2025-03-15T10:30:00Z"}`},
	"acc-c01-code":    {422, `{"status":"REJECTED","code":"INSUFFICIENT\u0000FUNDS","message":"no funds"}`},
	"acc-c01-message": {422, `{"status":"REJECTED","code":"INSUFFICIENT_FUNDS","message":"no\u0000funds"}`},
	"acc-c01-utf8":    {200, "{\"transactionId\":\"txn-\xff\",\"status\":\"APPROVED\",\"balance\":5500.00}"},
}

func (p *c01Provider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccountID string `json:"accountId"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	p.mu.Lock()
	p.hits[req.AccountID]++
	p.mu.Unlock()

	answer, ok := c01Answers[req.AccountID]
	if !ok {
		answer.status, answer.body = 200, `{"transactionId":"txn-ok","status":"APPROVED","balance":5500.00,"executedAt":"2025-03-15T10:30:00Z"}`
	}
	w.WriteHeader(answer.status)
	_, _ = io.WriteString(w, answer.body)
}

func (p *c01Provider) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, c := range p.hits {
		n += c
	}
	return n
}

// C-01 end to end with the real wiring and PostgreSQL: no request and no
// provider answer may end in an INSERT rejected for its text (a NUL or
// invalid UTF-8), which would leave money moved without a row.
func TestRun_C01_UnstorableTextNeverReachesPostgres(t *testing.T) {
	dsn := startPostgres(t)
	prov := &c01Provider{hits: map[string]int{}}
	provSrv := httptest.NewServer(prov)
	defer provSrv.Close()

	addr := freeAddr(t)
	url := "http://" + addr
	ctx, stop := context.WithCancel(context.Background())
	logs := &syncBuffer{}
	ran := make(chan error, 1)
	go func() {
		ran <- run(ctx, func() {}, env(map[string]string{
			"HTTP_ADDR":         addr,
			"DATABASE_URL":      dsn,
			"PROVIDER_BASE_URL": provSrv.URL,
		}), logs)
	}()
	defer func() {
		stop()
		select {
		case err := <-ran:
			if err != nil {
				t.Errorf("run: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("run did not return after the shutdown")
		}
	}()

	client := &http.Client{Timeout: 5 * time.Second}
	eventually(t, "GET /readyz = 200", func() bool {
		resp, err := client.Get(url + "/readyz") //nolint:noctx // test probe bounded by the client timeout.
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("service logs:\n%s", logs.String())
		}
	})

	const fields = `"type":"CREDIT","amount":1500.00,"currency":"MXN"`
	tests := []struct {
		name       string
		body       string
		wantStatus int
		wantCalls  int    // provider calls caused by this request
		wantInBody string // fragment of the response body
		wantRows   int    // rows for wantAccount after the request
		account    string
	}{
		// Request side: rejected before the provider, nothing persisted.
		{"description with NUL", `{"accountId":"acc-c01-desc",` + fields + `,"description":"hola\u0000mundo"}`,
			400, 0, `"field":"description"`, 0, "acc-c01-desc"},
		{"accountId with NUL", `{"accountId":"acc-c01\u0000x",` + fields + `}`,
			400, 0, `"field":"accountId"`, 0, ""},
		{"invalid UTF-8 body", "{\"accountId\":\"acc-c01-raw\"," + fields + ",\"description\":\"caf\xe9\"}",
			400, 0, `"code":"INVALID_REQUEST"`, 0, "acc-c01-raw"},
		{"description with line breaks is accepted", `{"accountId":"acc-c01-lines",` + fields + `,"description":"línea 1\nlínea 2\ttab"}`,
			201, 1, `"status":"EXECUTED"`, 1, "acc-c01-lines"},

		// Provider side: always persisted, never a PERSISTENCE_FAILED.
		{"transactionId with NUL", `{"accountId":"acc-c01-txid",` + fields + `}`,
			502, 1, `"code":"PROVIDER_INVALID_RESPONSE"`, 1, "acc-c01-txid"},
		{"code with NUL", `{"accountId":"acc-c01-code",` + fields + `}`,
			502, 1, `"code":"PROVIDER_INVALID_RESPONSE"`, 1, "acc-c01-code"},
		{"message with NUL keeps the rejection", `{"accountId":"acc-c01-message",` + fields + `}`,
			201, 1, `"status":"REJECTED"`, 1, "acc-c01-message"},
		{"invalid UTF-8 provider body", `{"accountId":"acc-c01-utf8",` + fields + `}`,
			502, 1, `"code":"PROVIDER_INVALID_RESPONSE"`, 1, "acc-c01-utf8"},
	}

	check, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open check pool: %v", err)
	}
	defer check.Close()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := prov.calls()

			resp, err := client.Post(url+"/transactions", "application/json", strings.NewReader(tt.body)) //nolint:noctx // test request bounded by the client timeout.
			if err != nil {
				t.Fatalf("POST: %v", err)
			}
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			body := string(raw)

			if resp.StatusCode == http.StatusInternalServerError || strings.Contains(body, "PERSISTENCE_FAILED") {
				t.Fatalf("got a persistence failure: %d %s", resp.StatusCode, body)
			}
			if resp.StatusCode != tt.wantStatus || !strings.Contains(body, tt.wantInBody) {
				t.Errorf("response = %d %s; want %d containing %s", resp.StatusCode, body, tt.wantStatus, tt.wantInBody)
			}
			if got := prov.calls() - before; got != tt.wantCalls {
				t.Errorf("provider calls = %d, want %d", got, tt.wantCalls)
			}
			if tt.account != "" {
				var rows int
				if err := check.QueryRow(context.Background(),
					`SELECT count(*) FROM transactions WHERE account_id = $1`, tt.account).Scan(&rows); err != nil {
					t.Fatalf("count rows: %v", err)
				}
				if rows != tt.wantRows {
					t.Errorf("rows for %s = %d, want %d", tt.account, rows, tt.wantRows)
				}
			}
		})
	}

	// Nothing in the log comes from a rejected INSERT.
	if out := logs.String(); strings.Contains(out, "invalid byte sequence") || strings.Contains(out, "SQLSTATE 22") {
		t.Error("logs show an INSERT rejected for its text")
	}
}
