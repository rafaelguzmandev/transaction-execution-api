package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
)

// mappingsDir holds the WireMock mappings that compose mounts as the mock.
const mappingsDir = "../../../deploy/wiremock/mappings"

// wiremockMapping lists the only keys a mapping may use. It is decoded with
// DisallowUnknownFields, so anything else (an extra header matcher, a
// transformer, a second endpoint pattern) fails the test.
type wiremockMapping struct {
	Name     string `json:"name"`
	Priority int    `json:"priority"`
	Request  struct {
		Method       string `json:"method"`
		URLPath      string `json:"urlPath"`
		BodyPatterns []struct {
			MatchesJSONPath struct {
				Expression string `json:"expression"`
				EqualTo    string `json:"equalTo"`
			} `json:"matchesJsonPath"`
		} `json:"bodyPatterns"`
	} `json:"request"`
	Response struct {
		Status                 int               `json:"status"`
		FixedDelayMilliseconds int               `json:"fixedDelayMilliseconds"`
		Headers                map[string]string `json:"headers"`
		JSONBody               json.RawMessage   `json:"jsonBody"`
	} `json:"response"`
}

// TestMappings_FR13_ProviderMockMatchesTheChallengeContract pins the mock to
// the challenge: one endpoint, scenarios selected only by accountId, response
// bodies with exactly the challenge's fields (identical where the challenge
// gives the body) and answers this client classifies as the README promises.
func TestMappings_FR13_ProviderMockMatchesTheChallengeContract(t *testing.T) {
	// The provider timeout of plan §8 (3 s) plus the connection-only retry.
	worstCase := WorstCase(3*time.Second, 1)

	tests := []struct {
		file      string
		accountID string // "" for the catch-all mapping
		status    int
		exactBody string // the challenge's literal body, when it gives one
		wantKeys  []string
		want      application.ProviderOutcome
		slow      bool // must outlast the client's worst case (acc-timeout)
	}{
		{
			file: "99-approved-default.json", status: 200, exactBody: approvedBody,
			wantKeys: []string{"balance", "executedAt", "status", "transactionId"},
			want:     application.OutcomeApproved,
		},
		{
			file: "01-insufficient-funds.json", accountID: "acc-insufficient-funds", status: 422, exactBody: rejectedBody,
			wantKeys: []string{"code", "message", "status"},
			want:     application.OutcomeRejected,
		},
		{
			// The challenge gives one failure body; this keeps its shape with
			// illustrative code and message.
			file: "02-provider-error.json", accountID: "acc-provider-error", status: 500,
			wantKeys: []string{"code", "message", "status"},
			want:     application.OutcomeRejected,
		},
		{
			// The provider does approve, just too late: that is why the
			// outcome is UNKNOWN and not FAILED.
			file: "03-timeout.json", accountID: "acc-timeout", status: 200, exactBody: approvedBody,
			wantKeys: []string{"balance", "executedAt", "status", "transactionId"},
			want:     application.OutcomeApproved,
			slow:     true,
		},
	}

	mappings := os.DirFS(mappingsDir)
	got, err := fs.Glob(mappings, "*.json")
	if err != nil {
		t.Fatalf("glob mappings: %v", err)
	}
	var want []string
	for _, tt := range tests {
		want = append(want, tt.file)
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("mapping files = %v, want exactly %v", got, want)
	}

	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			m := readMapping(t, mappings, tt.file)

			// One endpoint: the challenge's method and exact path.
			if m.Request.Method != "POST" || m.Request.URLPath != executePath {
				t.Errorf("request = %s %s, want POST %s", m.Request.Method, m.Request.URLPath, executePath)
			}

			// Scenarios are selected by accountId and nothing else.
			if tt.accountID == "" {
				if len(m.Request.BodyPatterns) != 0 {
					t.Errorf("catch-all mapping has %d body patterns, want 0", len(m.Request.BodyPatterns))
				}
			} else {
				p := m.Request.BodyPatterns
				if len(p) != 1 || p[0].MatchesJSONPath.Expression != "$.accountId" || p[0].MatchesJSONPath.EqualTo != tt.accountID {
					t.Errorf("body patterns = %+v, want only $.accountId == %q", p, tt.accountID)
				}
			}

			r := m.Response
			if r.Status != tt.status {
				t.Errorf("response status = %d, want %d", r.Status, tt.status)
			}
			if len(r.Headers) != 1 || r.Headers["Content-Type"] != "application/json" {
				t.Errorf("response headers = %v, want only Content-Type: application/json", r.Headers)
			}
			if keys := jsonKeys(t, r.JSONBody); !slices.Equal(keys, tt.wantKeys) {
				t.Errorf("response body fields = %v, want exactly %v", keys, tt.wantKeys)
			}
			if tt.exactBody != "" {
				var compact bytes.Buffer
				if err := json.Compact(&compact, r.JSONBody); err != nil {
					t.Fatalf("compact body: %v", err)
				}
				// Byte comparison keeps the decimal text: 5500.00 must not
				// become 5500.
				if compact.String() != tt.exactBody {
					t.Errorf("response body = %s, want the challenge's %s", compact.String(), tt.exactBody)
				}
			}

			delay := time.Duration(r.FixedDelayMilliseconds) * time.Millisecond
			if tt.slow && delay <= worstCase {
				t.Errorf("fixedDelay = %v, want more than the client's worst case %v", delay, worstCase)
			}
			if !tt.slow && delay != 0 {
				t.Errorf("fixedDelay = %v, want none", delay)
			}

			// The client reads the mock's answer as the scenario intends.
			// The delay is left out: the timeout path has its own tests (P-10).
			fp := newFakeProvider(t, reply(r.Status, string(r.JSONBody)))
			c := newTestClient(t, fp.srv.URL, time.Second, nil)
			res, err := c.Execute(context.Background(), testRequest)
			if err != nil {
				t.Fatalf("Execute error = %v, want outcome %s", err, tt.want)
			}
			if res.Outcome != tt.want {
				t.Errorf("outcome = %s, want %s", res.Outcome, tt.want)
			}
		})
	}
}

func readMapping(t *testing.T, fsys fs.FS, name string) wiremockMapping {
	t.Helper()
	raw, err := fs.ReadFile(fsys, name)
	if err != nil {
		t.Fatalf("read mapping: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var m wiremockMapping
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	return m
}

// jsonKeys returns the sorted top-level keys of a JSON object.
func jsonKeys(t *testing.T, body json.RawMessage) []string {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatalf("response body is not a JSON object: %v", err)
	}
	return slices.Sorted(maps.Keys(obj))
}
