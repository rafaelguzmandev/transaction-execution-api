//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Execution order and the circuit breaker.
//
// The tests below run sequentially, in the order they are declared (Go runs
// the top-level tests of a file in source order and none calls t.Parallel).
// The order is fixed on purpose: the circuit breaker (T17, an extension)
// opens after 5 consecutive provider failures and then answers 503 to every
// account for 30 s. Of these scenarios only S-04 (timeout) counts as a
// provider failure; S-02 is a 4xx rejection, which the breaker treats as a
// provider success (spec §6.3). So the suite never chains more than one
// failure (the limit is two) and passes the same with or without a breaker.
// A new scenario that hits acc-timeout or acc-provider-error must keep that
// limit, placing a successful call between failures if needed.

const (
	defaultAPIURL      = "http://localhost:8080"
	defaultWireMockURL = "http://localhost:8081"

	// requestTimeout bounds every call. S-04 waits for PROVIDER_TIMEOUT (3 s
	// in compose); the mock answers only after 10 s, so a response within
	// this bound also shows the API did not wait for the mock.
	requestTimeout = 8 * time.Second

	// Fixed accounts that select a WireMock scenario (deploy/wiremock/mappings).
	accountInsufficientFunds = "acc-insufficient-funds"
	accountTimeout           = "acc-timeout"
)

// Response fields of POST and GET (spec §5.1). The failure fields are the
// E-02 extension and only appear when status != EXECUTED.
var (
	successFields = []string{
		"id", "accountId", "type", "amount", "currency", "description",
		"status", "providerTransactionId", "balanceAfter", "createdAt",
	}
	failureFields  = append(slices.Clone(successFields), "failureCode", "failureMessage")
	providerFields = []string{"accountId", "type", "amount", "currency"}
)

// stack is the compose stack under test, reachable from the host.
type stack struct {
	api      string
	wiremock string
	client   *http.Client
}

// newStack points at the running stack and fails fast, with a hint, if the
// API is not ready. It does not wait: `make e2e` starts compose with --wait,
// so the healthchecks already passed.
func newStack(t *testing.T) stack {
	t.Helper()
	s := stack{
		api:      envOr("E2E_API_URL", defaultAPIURL),
		wiremock: envOr("E2E_WIREMOCK_URL", defaultWireMockURL),
		// No redirects: every expected answer is final.
		client: &http.Client{
			Timeout: requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	status, _, _ := s.do(t, http.MethodGet, s.api+"/readyz", nil)
	if status != http.StatusOK {
		t.Fatalf("API at %s is not ready (GET /readyz = %d); run the suite with `make e2e`", s.api, status)
	}
	return s
}

func TestE2E_S01_FR11_CreditApprovedIsExecutedAndPersisted(t *testing.T) {
	s := newStack(t)
	account := uniqueAccount("s01")

	status, header, tx := s.post(t, `{"accountId":"`+account+`","type":"CREDIT","amount":1500.00,"currency":"MXN","description":"Transferencia recibida"}`)

	if status != http.StatusCreated {
		t.Fatalf("POST status = %d, want 201; body %v", status, tx)
	}
	wantContentType(t, header, "application/json")
	wantFields(t, tx, successFields)
	wantValues(t, tx, map[string]any{
		"accountId":             account,
		"type":                  "CREDIT",
		"amount":                json.Number("1500.00"),
		"currency":              "MXN",
		"description":           "Transferencia recibida",
		"status":                "EXECUTED",
		"providerTransactionId": "txn-789",
		"balanceAfter":          json.Number("5500.00"),
	})
	wantID(t, tx)
	wantCreatedAt(t, tx)

	// FR-02: the provider got exactly one request with exactly 4 fields;
	// description never leaves the API.
	calls := s.providerRequests(t, account)
	if len(calls) != 1 {
		t.Fatalf("provider calls = %d, want 1", len(calls))
	}
	wantFields(t, calls[0], providerFields)
	wantValues(t, calls[0], map[string]any{
		"accountId": account, "type": "CREDIT", "amount": json.Number("1500.00"), "currency": "MXN",
	})

	// FR-08/FR-10: the persisted row is exactly what POST returned, and the
	// filters select it (or not) by every dimension.
	got := s.list(t, url.Values{"accountId": {account}, "status": {"EXECUTED"}, "type": {"CREDIT"}})
	if len(got) != 1 || !reflect.DeepEqual(got[0], tx) {
		t.Fatalf("GET by accountId+status+type = %v, want exactly the POST response %v", got, tx)
	}
	for _, q := range []url.Values{
		{"accountId": {account}, "type": {"DEBIT"}},
		{"accountId": {account}, "status": {"REJECTED"}},
	} {
		if got := s.list(t, q); len(got) != 0 {
			t.Errorf("GET %s = %d items, want 0", q.Encode(), len(got))
		}
	}
}

func TestE2E_S08_FR03_FR06_MinimumAmountBoundary(t *testing.T) {
	s := newStack(t)

	// FR-06: a violation is answered with 422 listing every violation,
	// without calling the provider and without persisting anything.
	rejected := []struct {
		name      string
		txType    string
		amount    string
		currency  string
		wantCodes []string
	}{
		{"amount equal to minimum", "CREDIT", "1.00", "MXN", []string{"AMOUNT_BELOW_MINIMUM"}},
		{"amount below minimum", "CREDIT", "0.99", "MXN", []string{"AMOUNT_BELOW_MINIMUM"}},
		{"zero amount", "CREDIT", "0", "MXN", []string{"AMOUNT_BELOW_MINIMUM"}},
		{"every violation at once", "DEBIT", "1.00", "mxn", []string{"AMOUNT_BELOW_MINIMUM", "UNSUPPORTED_CURRENCY"}},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			account := uniqueAccount("s08")

			status, header, body := s.post(t, `{"accountId":"`+account+`","type":"`+tc.txType+`","amount":`+tc.amount+`,"currency":"`+tc.currency+`"}`)

			if status != http.StatusUnprocessableEntity {
				t.Fatalf("POST status = %d, want 422; body %v", status, body)
			}
			wantContentType(t, header, "application/problem+json")
			if got := errorCodes(t, body); !slices.Equal(got, tc.wantCodes) {
				t.Errorf("error codes = %v, want %v", got, tc.wantCodes)
			}
			if n := len(s.providerRequests(t, account)); n != 0 {
				t.Errorf("provider calls = %d, want 0", n)
			}
			if got := s.list(t, url.Values{"accountId": {account}}); len(got) != 0 {
				t.Errorf("persisted rows = %d, want 0", len(got))
			}
		})
	}

	t.Run("amount just above minimum is executed", func(t *testing.T) {
		account := uniqueAccount("s08")

		status, _, tx := s.post(t, `{"accountId":"`+account+`","type":"CREDIT","amount":1.01,"currency":"MXN"}`)

		if status != http.StatusCreated {
			t.Fatalf("POST status = %d, want 201; body %v", status, tx)
		}
		wantValues(t, tx, map[string]any{"status": "EXECUTED", "amount": json.Number("1.01")})
		if n := len(s.providerRequests(t, account)); n != 1 {
			t.Errorf("provider calls = %d, want 1", n)
		}
		if got := s.list(t, url.Values{"accountId": {account}}); len(got) != 1 || !reflect.DeepEqual(got[0], tx) {
			t.Errorf("persisted rows = %v, want exactly the POST response", got)
		}
	})
}

func TestE2E_S02_FR11_InsufficientFundsIsRejectedAndPersisted(t *testing.T) {
	s := newStack(t)
	// The mock selects the scenario by this fixed account, so earlier runs
	// against the same stack may have left rows and journal entries: the
	// test counts calls as a delta and looks for its own transaction id.
	callsBefore := len(s.providerRequests(t, accountInsufficientFunds))

	status, _, tx := s.post(t, `{"accountId":"`+accountInsufficientFunds+`","type":"DEBIT","amount":500.00,"currency":"MXN"}`)

	if status != http.StatusCreated {
		t.Fatalf("POST status = %d, want 201; body %v", status, tx)
	}
	wantFields(t, tx, failureFields)
	wantValues(t, tx, map[string]any{
		"accountId":             accountInsufficientFunds,
		"type":                  "DEBIT",
		"amount":                json.Number("500.00"),
		"description":           nil,
		"status":                "REJECTED",
		"providerTransactionId": nil,
		"balanceAfter":          nil,
		"failureCode":           "INSUFFICIENT_FUNDS",
		"failureMessage":        "The account does not have enough balance to complete the transaction",
	})
	wantID(t, tx)
	if n := len(s.providerRequests(t, accountInsufficientFunds)) - callsBefore; n != 1 {
		t.Errorf("provider calls = %d, want 1", n)
	}

	got := s.findByID(t, url.Values{"accountId": {accountInsufficientFunds}, "status": {"REJECTED"}, "type": {"DEBIT"}}, tx["id"])
	if !reflect.DeepEqual(got, tx) {
		t.Errorf("persisted row = %v, want the POST response %v", got, tx)
	}
}

func TestE2E_S04_FR11_TimeoutIsUnknownAndNotRetried(t *testing.T) {
	s := newStack(t)
	callsBefore := len(s.providerRequests(t, accountTimeout))

	status, header, body := s.post(t, `{"accountId":"`+accountTimeout+`","type":"CREDIT","amount":100.00,"currency":"MXN"}`)

	if status != http.StatusGatewayTimeout {
		t.Fatalf("POST status = %d, want 504; body %v", status, body)
	}
	wantContentType(t, header, "application/problem+json")
	wantValues(t, body, map[string]any{"status": json.Number("504"), "code": "PROVIDER_TIMEOUT"})
	id, _ := body["transactionId"].(string)
	if id == "" {
		t.Fatalf("problem without transactionId: %v", body)
	}
	// The problem carries the persisted transaction with its status.
	embedded, _ := body["transaction"].(map[string]any)
	wantValues(t, embedded, map[string]any{"id": id, "status": "UNKNOWN", "failureCode": "PROVIDER_TIMEOUT"})

	// UNKNOWN is never retried: the provider saw exactly one request. The
	// mock logs it in its journal on arrival, before its 10 s delay, so the
	// count is already final when the API answers.
	if n := len(s.providerRequests(t, accountTimeout)) - callsBefore; n != 1 {
		t.Errorf("provider calls = %d, want 1 (no retry after a timeout)", n)
	}

	// The uncertain outcome is persisted and reachable by the reconciliation
	// query GET /transactions?status=UNKNOWN.
	got := s.findByID(t, url.Values{"accountId": {accountTimeout}, "status": {"UNKNOWN"}}, id)
	wantFields(t, got, failureFields)
	wantValues(t, got, map[string]any{
		"accountId":             accountTimeout,
		"type":                  "CREDIT",
		"amount":                json.Number("100.00"),
		"status":                "UNKNOWN",
		"providerTransactionId": nil,
		"balanceAfter":          nil,
		"failureCode":           "PROVIDER_TIMEOUT",
	})
}

// post sends a raw JSON body to POST /transactions. Amounts are written as
// literal JSON numbers, so no float64 is ever involved.
func (s stack) post(t *testing.T, body string) (int, http.Header, map[string]any) {
	t.Helper()
	status, header, raw := s.do(t, http.MethodPost, s.api+"/transactions", strings.NewReader(body))
	return status, header, decodeObject(t, raw)
}

// list returns the data of GET /transactions with the given filters.
func (s stack) list(t *testing.T, q url.Values) []map[string]any {
	t.Helper()
	status, header, raw := s.do(t, http.MethodGet, s.api+"/transactions?"+q.Encode(), nil)
	if status != http.StatusOK {
		t.Fatalf("GET /transactions?%s status = %d, want 200; body %s", q.Encode(), status, raw)
	}
	wantContentType(t, header, "application/json")
	var page struct {
		Data    []map[string]any `json:"data"`
		Page    int              `json:"page"`
		Limit   int              `json:"limit"`
		HasNext *bool            `json:"hasNext"`
	}
	decodeInto(t, raw, &page)
	if page.Data == nil || page.Page < 1 || page.Limit < 1 || page.HasNext == nil {
		t.Fatalf("GET /transactions?%s: malformed page %s", q.Encode(), raw)
	}
	return page.Data
}

// findByID looks for one transaction among the newest 100 that match the
// filters (order createdAt DESC). Every returned item must match them.
func (s stack) findByID(t *testing.T, q url.Values, id any) map[string]any {
	t.Helper()
	q.Set("limit", "100")
	var found map[string]any
	for _, tx := range s.list(t, q) {
		for key := range q {
			if key != "limit" && tx[key] != q.Get(key) {
				t.Errorf("GET ?%s returned %s=%v", q.Encode(), key, tx[key])
			}
		}
		if tx["id"] == id {
			found = tx
		}
	}
	if found == nil {
		t.Fatalf("transaction %v not found with GET ?%s", id, q.Encode())
	}
	return found
}

// providerRequests returns the bodies the mock received for an account. It
// reads WireMock's built-in request journal (admin API), which is not part
// of the provider contract and needs no change to the mappings.
func (s stack) providerRequests(t *testing.T, accountID string) []map[string]any {
	t.Helper()
	pattern, err := json.Marshal(map[string]any{
		"method":  "POST",
		"urlPath": "/provider/v1/execute",
		"bodyPatterns": []any{map[string]any{
			"matchesJsonPath": map[string]any{"expression": "$.accountId", "equalTo": accountID},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, raw := s.do(t, http.MethodPost, s.wiremock+"/__admin/requests/find", bytes.NewReader(pattern))
	if status != http.StatusOK {
		t.Fatalf("WireMock journal status = %d; body %s", status, raw)
	}
	var journal struct {
		Requests []struct {
			Body string `json:"body"`
		} `json:"requests"`
	}
	decodeInto(t, raw, &journal)
	bodies := make([]map[string]any, 0, len(journal.Requests))
	for _, r := range journal.Requests {
		bodies = append(bodies, decodeObject(t, []byte(r.Body)))
	}
	return bodies
}

// do performs one request and returns its status, headers and whole body.
// The body is always read and closed so connections are reused and released.
func (s stack) do(t *testing.T, method, target string, body io.Reader) (int, http.Header, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := s.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("%s %s: reading body: %v", method, target, err)
	}
	return res.StatusCode, res.Header, raw
}

// decodeInto decodes with UseNumber: amounts stay as their exact JSON text
// (json.Number("1500.00")), never float64.
func decodeInto(t *testing.T, raw []byte, v any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("decoding %s: %v", raw, err)
	}
}

func decodeObject(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	decodeInto(t, raw, &m)
	return m
}

func wantFields(t *testing.T, obj map[string]any, want []string) {
	t.Helper()
	got := slices.Sorted(maps.Keys(obj))
	if want = slices.Sorted(slices.Values(want)); !slices.Equal(got, want) {
		t.Errorf("fields = %v, want exactly %v", got, want)
	}
}

func wantValues(t *testing.T, obj, want map[string]any) {
	t.Helper()
	for key, w := range want {
		if got, ok := obj[key]; !ok || got != w {
			t.Errorf("%s = %#v, want %#v", key, got, w)
		}
	}
}

func wantID(t *testing.T, tx map[string]any) {
	t.Helper()
	if id, _ := tx["id"].(string); id == "" {
		t.Errorf("id = %#v, want a non-empty string", tx["id"])
	}
}

func wantCreatedAt(t *testing.T, tx map[string]any) {
	t.Helper()
	s, _ := tx["createdAt"].(string)
	if ts, err := time.Parse(time.RFC3339Nano, s); err != nil || ts.Location() != time.UTC {
		t.Errorf("createdAt = %#v, want an RFC 3339 UTC timestamp", tx["createdAt"])
	}
}

func wantContentType(t *testing.T, h http.Header, want string) {
	t.Helper()
	if got := h.Get("Content-Type"); !strings.HasPrefix(got, want) {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}
}

// errorCodes returns the codes of a problem's errors, in order.
func errorCodes(t *testing.T, problem map[string]any) []string {
	t.Helper()
	items, _ := problem["errors"].([]any)
	var codes []string
	for _, it := range items {
		e, _ := it.(map[string]any)
		code, _ := e["code"].(string)
		codes = append(codes, code)
	}
	return codes
}

// uniqueAccount returns an account id no other run uses, so the default
// (approving) mapping answers and the filters see only this test's rows.
func uniqueAccount(scenario string) string {
	return "e2e-" + scenario + "-" + strings.ToLower(rand.Text())
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
