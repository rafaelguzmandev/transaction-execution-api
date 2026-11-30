package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// invalidApprovalGateway answers like P-02: an approval that cannot be
// trusted, so the outcome is UNKNOWN.
type invalidApprovalGateway struct{ calls int }

func (g *invalidApprovalGateway) Execute(context.Context, application.ProviderRequest) (application.ProviderResult, error) {
	g.calls++
	return application.ProviderResult{}, fmt.Errorf("%w: balance has 3 decimals", application.ErrProviderInvalidResponse)
}

// downRepository fails every Save, like a database that stays down.
type downRepository struct{ calls int }

func (r *downRepository) Save(context.Context, domain.Transaction) error {
	r.calls++
	return errors.New("pq: connection refused at 10.0.0.7")
}

func (r *downRepository) List(context.Context, application.ListFilter, application.Page) ([]domain.Transaction, error) {
	return nil, nil
}

type fixedID string

func (id fixedID) NewID() string { return string(id) }

// S-24 through the real use case: the 500 body stays the PERSISTENCE_FAILED
// contract, with nothing internal, while the ERROR log keeps our id and the
// provider error needed to reconcile the movement.
func TestLogs_S24_PersistenceFailureIsLoggedWithoutLeakingInternals(t *testing.T) {
	gateway, repo := &invalidApprovalGateway{}, &downRepository{}
	clock := fixedClock{t: challengeCreatedAt}
	exec := application.NewExecute(gateway, repo, clock, fixedID("tx-p02"), domain.DefaultPolicy(), time.Second)
	logs := &bytes.Buffer{}
	s := &server{exec: nil, list: &fakeLister{}, logs: logs}
	s.handler = WithRequestID(New(exec, s.list, clock, slog.New(slog.NewJSONHandler(logs, nil))))

	rec := s.post(challengeRequest)

	assertStatus(t, rec, http.StatusInternalServerError)
	body := rec.Body.String()
	for _, want := range []string{`"code":"PERSISTENCE_FAILED"`, `"transactionId":"tx-p02"`, `"transactionStatus":"UNKNOWN"`} {
		if !strings.Contains(body, want) {
			t.Errorf("body = %s, want it to contain %s", body, want)
		}
	}
	// spec §6.4: providerTransactionId only for EXECUTED; no internal details.
	for _, leak := range []string{"providerTransactionId", "10.0.0.7", "decimals"} {
		if strings.Contains(body, leak) {
			t.Errorf("body = %s, leaks %q", body, leak)
		}
	}
	if gateway.calls != 1 || repo.calls != 3 {
		t.Errorf("provider calls = %d, save calls = %d, want 1 and 3", gateway.calls, repo.calls)
	}

	l := s.logLine(t, "transaction could not be recorded")
	if l["level"] != "ERROR" || l["transaction_id"] != "tx-p02" || l["transaction_status"] != "UNKNOWN" {
		t.Errorf("persistence log = %v", l)
	}
	if e, _ := l["error"].(string); !strings.Contains(e, "provider invalid response") {
		t.Errorf("logged error = %q, want it to keep the provider error", e)
	}
}
