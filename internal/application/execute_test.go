package application

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

const (
	testTxID             = "0192f8a0-0000-7000-8000-000000000042"
	testProviderDeadline = 4 * time.Second
)

var testNow = time.Date(2026, 11, 28, 10, 30, 0, 123456789, time.FixedZone("CST", -6*3600))

var errDBDown = errors.New("db down")

// harness wires Execute with fresh fakes that share one event log.
type harness struct {
	log      *eventLog
	provider *fakeProvider
	repo     *fakeRepository
	clock    *fakeClock
	ids      *fakeIDGenerator
	uc       *Execute
	// waits records each backoff Execute asked for between Save attempts.
	waits []time.Duration
}

func newHarness(t *testing.T, result ProviderResult, providerErr error) *harness {
	t.Helper()
	log := &eventLog{}
	h := &harness{
		log:      log,
		provider: &fakeProvider{Result: result, Err: providerErr, log: log},
		repo:     &fakeRepository{log: log},
		clock:    &fakeClock{T: testNow, log: log},
		ids:      &fakeIDGenerator{ID: testTxID, log: log},
	}
	h.uc = NewExecute(h.provider, h.repo, h.clock, h.ids, domain.DefaultPolicy(), testProviderDeadline)
	// Tests must not sleep: the waits are recorded instead and checked by
	// their own test.
	h.uc.saveWait = func(ctx context.Context, d time.Duration) bool {
		h.waits = append(h.waits, d)
		return ctx.Err() == nil
	}
	return h
}

func money(t *testing.T, s string) *domain.Money {
	t.Helper()
	m, err := domain.ParseMoney(s)
	if err != nil {
		t.Fatalf("ParseMoney(%q) error = %v", s, err)
	}
	return &m
}

func validCommand(t *testing.T) ExecuteCommand {
	t.Helper()
	description := "Payroll deposit"
	return ExecuteCommand{
		AccountID:   "ACC-001",
		Type:        domain.TypeCredit,
		Amount:      money(t, "1500.00"),
		Currency:    "MXN",
		Description: &description,
	}
}

func approved() ProviderResult {
	return ProviderResult{
		Outcome:       OutcomeApproved,
		TransactionID: "txn-789",
		Balance:       domain.Money(2_500_000),
		ExecutedAt:    time.Date(2026, 11, 28, 16, 30, 1, 0, time.UTC),
	}
}

func rejected(code, message string) ProviderResult {
	return ProviderResult{Outcome: OutcomeRejected, Code: code, Message: message}
}

// assertCalls checks how many times the provider and the repository were hit.
func (h *harness) assertCalls(t *testing.T, provider, save int) {
	t.Helper()
	if got := h.provider.Calls(); got != provider {
		t.Errorf("provider calls = %d, want %d", got, provider)
	}
	if got := h.repo.Calls(); got != save {
		t.Errorf("repository Save calls = %d, want %d", got, save)
	}
}

// assertPersisted checks that exactly the returned transaction was saved.
func (h *harness) assertPersisted(t *testing.T, got domain.Transaction) {
	t.Helper()
	if len(h.repo.saved) != 1 {
		t.Fatalf("saved transactions = %d, want 1", len(h.repo.saved))
	}
	if h.repo.saved[0] != got {
		t.Fatalf("saved transaction = %+v, want the returned one %+v", h.repo.saved[0], got)
	}
}

func TestExecute_S01_FR08_ApprovedIsExecutedAndPersisted(t *testing.T) {
	h := newHarness(t, approved(), nil)

	tx, err := h.uc.Execute(context.Background(), validCommand(t))
	if err != nil {
		t.Fatalf("Execute() error = %v, want nil", err)
	}

	if tx.Status() != domain.StatusExecuted {
		t.Fatalf("Status() = %q, want %q", tx.Status(), domain.StatusExecuted)
	}
	if tx.ID() != testTxID {
		t.Errorf("ID() = %q, want %q", tx.ID(), testTxID)
	}
	if got := tx.ProviderTransactionID(); got != "txn-789" {
		t.Errorf("ProviderTransactionID() = %q, want %q", got, "txn-789")
	}
	if bal, ok := tx.BalanceAfter(); !ok || bal != domain.Money(2_500_000) {
		t.Errorf("BalanceAfter() = %v, %v; want 25000.00, true", bal, ok)
	}
	if at, ok := tx.ProviderExecutedAt(); !ok || !at.Equal(approved().ExecutedAt) {
		t.Errorf("ProviderExecutedAt() = %v, %v; want %v, true", at, ok, approved().ExecutedAt)
	}
	if tx.FailureCode() != "" {
		t.Errorf("FailureCode() = %q, want empty", tx.FailureCode())
	}
	h.assertCalls(t, 1, 1)
	h.assertPersisted(t, tx)
}

func TestExecute_S02_S03_FR11_RejectedIsPersistedWithoutError(t *testing.T) {
	tests := []struct {
		name   string
		result ProviderResult
	}{
		// The HTTP status (4xx in S-02, 5xx in S-03) is the gateway's concern:
		// both arrive here as a confirmed rejection.
		{"S02 insufficient funds", rejected("INSUFFICIENT_FUNDS", "The account does not have enough balance")},
		{"S03 provider error with REJECTED body", rejected("PROVIDER_ERROR", "Internal error")},
		{"rejection without message", rejected("ACCOUNT_BLOCKED", "")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, tt.result, nil)

			tx, err := h.uc.Execute(context.Background(), validCommand(t))
			if err != nil {
				t.Fatalf("Execute() error = %v, want nil (a rejection is not an error)", err)
			}

			if tx.Status() != domain.StatusRejected {
				t.Fatalf("Status() = %q, want %q", tx.Status(), domain.StatusRejected)
			}
			if tx.FailureCode() != tt.result.Code {
				t.Errorf("FailureCode() = %q, want %q", tx.FailureCode(), tt.result.Code)
			}
			if tx.FailureMessage() != tt.result.Message {
				t.Errorf("FailureMessage() = %q, want %q", tx.FailureMessage(), tt.result.Message)
			}
			if _, ok := tx.BalanceAfter(); ok {
				t.Error("BalanceAfter() ok = true, want false for REJECTED")
			}
			h.assertCalls(t, 1, 1)
			h.assertPersisted(t, tx)
		})
	}
}

func TestExecute_S04_S05_S06_S07_FR11_ProviderErrorsArePersistedAndReturned(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus domain.Status
		wantCode   string
		wantErr    error
	}{
		{"S04 timeout is UNKNOWN", ErrProviderTimeout,
			domain.StatusUnknown, FailureCodeProviderTimeout, ErrProviderTimeout},
		{"S05 unreachable is FAILED", fmt.Errorf("dial tcp: connection refused: %w", ErrProviderUnavailable),
			domain.StatusFailed, FailureCodeProviderUnavailable, ErrProviderUnavailable},
		{"S06 breaker open is FAILED", fmt.Errorf("circuit breaker is open: %w", ErrProviderUnavailable),
			domain.StatusFailed, FailureCodeProviderUnavailable, ErrProviderUnavailable},
		{"S07 unreadable body is UNKNOWN", &InvalidResponseError{Err: errors.New("invalid character")},
			domain.StatusUnknown, FailureCodeProviderInvalidResponse, ErrProviderInvalidResponse},
		// When in doubt, UNKNOWN: an error the gateway did not classify, or
		// one that claims to be both "never sent" and "maybe executed".
		{"untyped error is UNKNOWN", errors.New("something unexpected"),
			domain.StatusUnknown, FailureCodeProviderInvalidResponse, ErrProviderInvalidResponse},
		{"unavailable and timeout at once is UNKNOWN", errors.Join(ErrProviderUnavailable, ErrProviderTimeout),
			domain.StatusUnknown, FailureCodeProviderTimeout, ErrProviderTimeout},
		{"unavailable and invalid response at once is UNKNOWN", errors.Join(ErrProviderUnavailable, ErrProviderInvalidResponse),
			domain.StatusUnknown, FailureCodeProviderInvalidResponse, ErrProviderInvalidResponse},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, ProviderResult{}, tt.err)

			tx, err := h.uc.Execute(context.Background(), validCommand(t))

			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Execute() error = %v, want errors.Is %v", err, tt.wantErr)
			}
			if errors.Is(err, ErrPersistence) {
				t.Fatalf("Execute() error = %v, must not be ErrPersistence when Save succeeded", err)
			}
			if tx.Status() != tt.wantStatus {
				t.Fatalf("Status() = %q, want %q", tx.Status(), tt.wantStatus)
			}
			// 503 tells the client a retry is safe: an UNKNOWN must never map to it.
			if tt.wantStatus == domain.StatusUnknown && errors.Is(err, ErrProviderUnavailable) {
				t.Errorf("Execute() error = %v matches ErrProviderUnavailable for an UNKNOWN", err)
			}
			if tx.FailureCode() != tt.wantCode {
				t.Errorf("FailureCode() = %q, want %q", tx.FailureCode(), tt.wantCode)
			}
			if tx.FailureMessage() == "" {
				t.Error("FailureMessage() is empty, want a message for FAILED/UNKNOWN")
			}
			if tx.ID() != testTxID {
				t.Errorf("ID() = %q, want %q (the handler returns it in the problem)", tx.ID(), testTxID)
			}
			// Constitution §3: a provider error is never retried here.
			h.assertCalls(t, 1, 1)
			h.assertPersisted(t, tx)
		})
	}
}

// P-02: the provider id read from an untrustworthy approval must survive the
// wrapping, so the handler can log it for reconciliation.
func TestExecute_FR11_InvalidResponseKeepsProviderIDForLogs(t *testing.T) {
	h := newHarness(t, ProviderResult{}, &InvalidResponseError{ProviderTransactionID: "txn-555"})

	tx, err := h.uc.Execute(context.Background(), validCommand(t))

	var ire *InvalidResponseError
	if !errors.As(err, &ire) || ire.ProviderTransactionID != "txn-555" {
		t.Fatalf("Execute() error = %v, want *InvalidResponseError with ProviderTransactionID txn-555", err)
	}
	if tx.Status() != domain.StatusUnknown || tx.ProviderTransactionID() != "" {
		t.Fatalf("tx = %q/%q, want UNKNOWN without provider id (never EXECUTED)", tx.Status(), tx.ProviderTransactionID())
	}
}

// The gateway promises a checked result; if it breaks that promise the money
// may have moved, so it is UNKNOWN, never FAILED or a silent success.
func TestExecute_FR11_ResultBreakingTheGatewayContractIsUnknown(t *testing.T) {
	tests := []struct {
		name   string
		result ProviderResult
		err    error
	}{
		{"approved without provider id", ProviderResult{Outcome: OutcomeApproved, Balance: 100}, nil},
		{"rejected without code", ProviderResult{Outcome: OutcomeRejected, Message: "no"}, nil},
		{"unknown outcome", ProviderResult{Outcome: "PENDING"}, nil},
		{"zero result without error", ProviderResult{}, nil},
		{"approved result with unavailable error", approved(), ErrProviderUnavailable},
		{"rejected result with unavailable error", rejected("X", ""), ErrProviderUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, tt.result, tt.err)

			tx, err := h.uc.Execute(context.Background(), validCommand(t))

			if !errors.Is(err, ErrProviderInvalidResponse) {
				t.Fatalf("Execute() error = %v, want ErrProviderInvalidResponse", err)
			}
			if errors.Is(err, ErrProviderUnavailable) {
				t.Fatalf("Execute() error = %v, must not map to 503 (FAILED)", err)
			}
			if tx.Status() != domain.StatusUnknown || tx.FailureCode() != FailureCodeProviderInvalidResponse {
				t.Fatalf("tx = %q/%q, want UNKNOWN/%s", tx.Status(), tx.FailureCode(), FailureCodeProviderInvalidResponse)
			}
			h.assertCalls(t, 1, 1)
			h.assertPersisted(t, tx)
		})
	}
}

func TestExecute_FR06_S18_ViolationNeverReachesProviderNorRepository(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*ExecuteCommand)
		wantErrors int
	}{
		{"FR03 amount equal to minimum", func(c *ExecuteCommand) { c.Amount = money(t, "1.00") }, 1},
		{"FR03 zero amount", func(c *ExecuteCommand) { c.Amount = money(t, "0") }, 1},
		{"FR04 debit over limit", func(c *ExecuteCommand) { c.Type = domain.TypeDebit; c.Amount = money(t, "10000.01") }, 1},
		{"FR05 lowercase currency", func(c *ExecuteCommand) { c.Currency = "mxn" }, 1},
		{"FR06 S11 every violation at once", func(c *ExecuteCommand) { c.Amount = money(t, "0.50"); c.Currency = "USD" }, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, approved(), nil)
			cmd := validCommand(t)
			tt.mutate(&cmd)

			tx, err := h.uc.Execute(context.Background(), cmd)

			if !errors.Is(err, domain.ErrBusinessRule) {
				t.Fatalf("Execute() error = %v, want ErrBusinessRule", err)
			}
			var ve *domain.ValidationError
			if !errors.As(err, &ve) || len(ve.Errors) != tt.wantErrors {
				t.Fatalf("Execute() error = %v, want *ValidationError with %d errors", err, tt.wantErrors)
			}
			if tx != (domain.Transaction{}) {
				t.Errorf("Execute() tx = %+v, want zero Transaction", tx)
			}
			h.assertCalls(t, 0, 0)
		})
	}
}

func TestExecute_FR01_FormatErrorNeverReachesProviderNorRepository(t *testing.T) {
	h := newHarness(t, approved(), nil)
	cmd := validCommand(t)
	cmd.Type = "TRANSFER"
	cmd.Amount = nil

	tx, err := h.uc.Execute(context.Background(), cmd)

	if !errors.Is(err, domain.ErrInvalidRequest) {
		t.Fatalf("Execute() error = %v, want ErrInvalidRequest", err)
	}
	var ve *domain.ValidationError
	if !errors.As(err, &ve) || len(ve.Errors) != 2 {
		t.Fatalf("Execute() error = %v, want *ValidationError with 2 errors", err)
	}
	if tx != (domain.Transaction{}) {
		t.Errorf("Execute() tx = %+v, want zero Transaction", tx)
	}
	h.assertCalls(t, 0, 0)
}

func TestExecute_S17_FR07_ProviderReceivesOnlyTheFourFields(t *testing.T) {
	h := newHarness(t, approved(), nil)
	cmd := validCommand(t)
	cmd.Type = domain.TypeDebit

	tx, err := h.uc.Execute(context.Background(), cmd)
	if err != nil {
		t.Fatalf("Execute() error = %v, want nil", err)
	}

	want := ProviderRequest{AccountID: "ACC-001", Type: domain.TypeDebit, Amount: domain.Money(150_000), Currency: "MXN"}
	if len(h.provider.requests) != 1 || h.provider.requests[0] != want {
		t.Fatalf("provider requests = %+v, want exactly [%+v]", h.provider.requests, want)
	}
	// The description is kept locally, it just never reaches the provider.
	if d, ok := tx.Description(); !ok || d != "Payroll deposit" {
		t.Errorf("Description() = %q, %v; want %q, true", d, ok, "Payroll deposit")
	}
}

func TestExecute_FR02_IDAndCreatedAtAreGeneratedBeforeTheProvider(t *testing.T) {
	h := newHarness(t, approved(), nil)

	tx, err := h.uc.Execute(context.Background(), validCommand(t))
	if err != nil {
		t.Fatalf("Execute() error = %v, want nil", err)
	}

	want := []string{"id", "clock", "provider", "save"}
	if got := h.log.all(); !slices.Equal(got, want) {
		t.Fatalf("call order = %v, want %v", got, want)
	}
	if h.ids.calls != 1 || h.clock.calls != 1 {
		t.Errorf("NewID calls = %d, Now calls = %d; want 1 and 1", h.ids.calls, h.clock.calls)
	}
	wantCreated := testNow.UTC().Truncate(time.Microsecond)
	if !tx.CreatedAt().Equal(wantCreated) || tx.CreatedAt().Location() != time.UTC {
		t.Errorf("CreatedAt() = %v, want %v in UTC", tx.CreatedAt(), wantCreated)
	}
}

func TestExecute_S13_NFR02_SaveIsRetriedWithTheSameID(t *testing.T) {
	h := newHarness(t, approved(), nil)
	h.repo.FailTimes, h.repo.FailErr = 2, errDBDown

	tx, err := h.uc.Execute(context.Background(), validCommand(t))
	if err != nil {
		t.Fatalf("Execute() error = %v, want nil after the third attempt succeeds", err)
	}

	h.assertCalls(t, 1, 3)
	for i, attempt := range h.repo.attempted {
		if attempt != tx {
			t.Errorf("attempt %d saved %+v, want the same transaction (same id) %+v", i+1, attempt, tx)
		}
	}
	h.assertPersisted(t, tx)
}

func TestExecute_S13_NFR02_PersistenceFailureAfterApprovalKeepsTheOutcome(t *testing.T) {
	h := newHarness(t, approved(), nil)
	h.repo.FailTimes, h.repo.FailErr = 100, errDBDown

	tx, err := h.uc.Execute(context.Background(), validCommand(t))

	if !errors.Is(err, ErrPersistence) {
		t.Fatalf("Execute() error = %v, want ErrPersistence", err)
	}
	if !errors.Is(err, errDBDown) {
		t.Errorf("Execute() error = %v, want it to keep the cause for logs", err)
	}
	// 1 attempt + 2 retries; the provider is never called again.
	h.assertCalls(t, 1, 3)
	if len(h.repo.saved) != 0 {
		t.Fatalf("saved = %d, want 0", len(h.repo.saved))
	}
	if tx.Status() != domain.StatusExecuted || tx.ProviderTransactionID() != "txn-789" || tx.ID() != testTxID {
		t.Fatalf("tx = %q/%q/%q, want EXECUTED/txn-789/%s for the 500 body",
			tx.Status(), tx.ProviderTransactionID(), tx.ID(), testTxID)
	}
}

// Spec §6.4: PERSISTENCE_FAILED (500) prevails over 502/503/504, so the
// returned error must not match any provider sentinel.
func TestExecute_S24_NFR02_PersistenceFailurePrevailsOverProviderError(t *testing.T) {
	tests := []struct {
		name       string
		result     ProviderResult
		err        error
		wantStatus domain.Status
	}{
		{"S24 timeout", ProviderResult{}, ErrProviderTimeout, domain.StatusUnknown},
		{"invalid response", ProviderResult{}, &InvalidResponseError{}, domain.StatusUnknown},
		{"unavailable", ProviderResult{}, ErrProviderUnavailable, domain.StatusFailed},
		{"rejected", rejected("INSUFFICIENT_FUNDS", ""), nil, domain.StatusRejected},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, tt.result, tt.err)
			h.repo.FailTimes, h.repo.FailErr = 100, errDBDown

			tx, err := h.uc.Execute(context.Background(), validCommand(t))

			if !errors.Is(err, ErrPersistence) {
				t.Fatalf("Execute() error = %v, want ErrPersistence", err)
			}
			for _, providerErr := range []error{ErrProviderTimeout, ErrProviderUnavailable, ErrProviderInvalidResponse} {
				if errors.Is(err, providerErr) {
					t.Errorf("Execute() error matches %v; ErrPersistence must prevail", providerErr)
				}
			}
			if tx.Status() != tt.wantStatus {
				t.Errorf("Status() = %q, want %q", tx.Status(), tt.wantStatus)
			}
			h.assertCalls(t, 1, 3)
		})
	}
}

// M-03 (P-02 + S-24): when the save also fails, ErrPersistence still
// prevails, but the provider id read from the invalid approval, and the
// provider error itself, survive for the reconciliation log.
func TestExecute_S24_P02_PersistenceFailureKeepsTheProviderIDForReconciliation(t *testing.T) {
	h := newHarness(t, ProviderResult{}, &InvalidResponseError{ProviderTransactionID: "txn-555", Err: errors.New("balance has 3 decimals")})
	h.repo.FailTimes, h.repo.FailErr = 100, errDBDown

	tx, err := h.uc.Execute(context.Background(), validCommand(t))

	var perr *PersistenceError
	if !errors.As(err, &perr) {
		t.Fatalf("Execute() error = %v, want *PersistenceError", err)
	}
	if !errors.Is(err, ErrPersistence) || !errors.Is(err, errDBDown) {
		t.Errorf("Execute() error = %v, want ErrPersistence and the save cause", err)
	}
	if errors.Is(err, ErrProviderInvalidResponse) {
		t.Errorf("Execute() error matches ErrProviderInvalidResponse; ErrPersistence must prevail")
	}
	if perr.TransactionID != testTxID || perr.ProviderTransactionID != "txn-555" {
		t.Errorf("PersistenceError ids = %q/%q, want %s/txn-555", perr.TransactionID, perr.ProviderTransactionID, testTxID)
	}
	var ire *InvalidResponseError
	if !errors.As(perr.OutcomeErr, &ire) || ire.ProviderTransactionID != "txn-555" {
		t.Errorf("OutcomeErr = %v, want the original *InvalidResponseError", perr.OutcomeErr)
	}
	if tx.Status() != domain.StatusUnknown || tx.ProviderTransactionID() != "" {
		t.Errorf("tx = %q/%q, want UNKNOWN without provider id", tx.Status(), tx.ProviderTransactionID())
	}
}

// After an approval the provider id comes from the transaction itself, and
// there is no provider error to keep.
func TestExecute_S13_PersistenceErrorCarriesTheExecutedProviderID(t *testing.T) {
	h := newHarness(t, approved(), nil)
	h.repo.FailTimes, h.repo.FailErr = 100, errDBDown

	_, err := h.uc.Execute(context.Background(), validCommand(t))

	var perr *PersistenceError
	if !errors.As(err, &perr) || perr.ProviderTransactionID != "txn-789" || perr.OutcomeErr != nil {
		t.Fatalf("Execute() error = %#v, want *PersistenceError with txn-789 and no OutcomeErr", err)
	}
}

// ADR-0005: if the client disconnects after the money moved, the row is
// still written. Both calls get a context detached from the request's
// cancellation, with their own deadline, that still carries its values.
func TestExecute_NFR02_ProviderAndSaveUseDetachedContextsWithOwnDeadline(t *testing.T) {
	h := newHarness(t, approved(), nil)
	parent, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "req-1"))
	cancel() // the client is already gone

	tx, err := h.uc.Execute(parent, validCommand(t))
	if err != nil {
		t.Fatalf("Execute() error = %v, want nil", err)
	}

	if h.provider.Calls() != 1 || h.repo.Calls() != 1 {
		t.Fatalf("calls provider=%d save=%d, want 1 and 1", h.provider.Calls(), h.repo.Calls())
	}
	if h.provider.ctxErr != nil || h.repo.ctxErrs[0] != nil {
		t.Fatalf("ctx errors provider=%v save=%v, want nil (detached from the client)", h.provider.ctxErr, h.repo.ctxErrs[0])
	}
	if h.provider.ctxValue != "req-1" || h.repo.ctxValue != "req-1" {
		t.Errorf("ctx values provider=%v save=%v, want req-1 (kept for logs)", h.provider.ctxValue, h.repo.ctxValue)
	}
	assertDeadlineWithin(t, "provider", h.provider.deadline, h.provider.hasDL, testProviderDeadline)
	assertDeadlineWithin(t, "save", h.repo.deadlines[0], !h.repo.deadlines[0].IsZero(), SaveDeadline)
	h.assertPersisted(t, tx)
}

func assertDeadlineWithin(t *testing.T, name string, dl time.Time, ok bool, budget time.Duration) {
	t.Helper()
	if !ok {
		t.Fatalf("%s context has no deadline", name)
	}
	// The deadline is set from the real clock by context.WithTimeout; a
	// second of slack keeps the check stable under -race.
	if left := time.Until(dl); left > budget || left < budget-time.Second {
		t.Errorf("%s deadline in %v, want about %v", name, left, budget)
	}
}

// ADR-0005: the 5 s budget covers the INSERT and its retries, not each try.
func TestExecute_NFR02_SaveRetriesShareOneDeadline(t *testing.T) {
	h := newHarness(t, approved(), nil)
	h.repo.FailTimes, h.repo.FailErr = 2, errDBDown

	if _, err := h.uc.Execute(context.Background(), validCommand(t)); err != nil {
		t.Fatalf("Execute() error = %v, want nil", err)
	}

	first := h.repo.deadlines[0]
	for i, dl := range h.repo.deadlines {
		if !dl.Equal(first) {
			t.Errorf("attempt %d deadline = %v, want the shared %v", i+1, dl, first)
		}
	}
}

func TestExecute_NFR02_SaveStopsRetryingWhenItsDeadlinePasses(t *testing.T) {
	h := newHarness(t, approved(), nil)
	h.repo.FailTimes, h.repo.FailErr = 100, errDBDown
	h.uc.saveDeadline = 20 * time.Millisecond
	h.uc.saveWait = wait // the real one: its first backoff outlasts the budget

	tx, err := h.uc.Execute(context.Background(), validCommand(t))

	if !errors.Is(err, ErrPersistence) || !errors.Is(err, errDBDown) {
		t.Fatalf("Execute() error = %v, want ErrPersistence wrapping the last Save error", err)
	}
	if tx.Status() != domain.StatusExecuted {
		t.Errorf("Status() = %q, want EXECUTED", tx.Status())
	}
	h.assertCalls(t, 1, 1)
}

func TestNewExecute_NFR02_PersistenceDefaults(t *testing.T) {
	uc := NewExecute(&fakeProvider{}, &fakeRepository{}, &fakeClock{}, &fakeIDGenerator{}, domain.DefaultPolicy(), time.Second)
	if uc.saveDeadline != 5*time.Second {
		t.Errorf("saveDeadline = %v, want 5s", uc.saveDeadline)
	}
	// ADR-0005: at most 2 retries, all of them inside the deadline.
	want := []time.Duration{100 * time.Millisecond, 400 * time.Millisecond}
	if !slices.Equal(uc.saveBackoffs, want) {
		t.Errorf("saveBackoffs = %v, want %v", uc.saveBackoffs, want)
	}
	if uc.providerDeadline != time.Second {
		t.Fatalf("providerDeadline = %v, want 1s", uc.providerDeadline)
	}
}

// ADR-0005: an INSERT that fails fast (connection refused, a restarting
// server) must not burn its 2 retries in ~100 ms. The waits grow, so the
// attempts cover a short database blip instead of three instants in a row.
func TestExecute_S13_NFR02_SaveBackoffGrowsBetweenRetries(t *testing.T) {
	h := newHarness(t, approved(), nil)
	h.uc.saveBackoffs = []time.Duration{100 * time.Millisecond, 400 * time.Millisecond}
	h.repo.FailTimes, h.repo.FailErr = 100, errDBDown

	_, err := h.uc.Execute(context.Background(), validCommand(t))

	if !errors.Is(err, ErrPersistence) {
		t.Fatalf("Execute() error = %v, want ErrPersistence", err)
	}
	h.assertCalls(t, 1, 3)
	if want := h.uc.saveBackoffs; !slices.Equal(h.waits, want) {
		t.Errorf("waits between Save attempts = %v, want %v", h.waits, want)
	}
}

// P-13: the breaker's error is an ErrProviderUnavailable, so the transaction
// is FAILED and persisted like P-12, and the error keeps its RetryAfter for
// the handler's Retry-After header.
func TestExecute_S06_P13_OpenBreakerIsPersistedAsFailedWithRetryAfter(t *testing.T) {
	h := newHarness(t, ProviderResult{}, &CircuitOpenError{RetryAfter: 30 * time.Second})

	tx, err := h.uc.Execute(context.Background(), validCommand(t))

	var open *CircuitOpenError
	if !errors.As(err, &open) {
		t.Fatalf("Execute() error = %v, want *CircuitOpenError in the chain", err)
	}
	if open.RetryAfter != 30*time.Second {
		t.Errorf("RetryAfter = %v, want 30s", open.RetryAfter)
	}
	if !errors.Is(err, ErrProviderUnavailable) {
		t.Errorf("Execute() error = %v, want errors.Is ErrProviderUnavailable", err)
	}
	if tx.Status() != domain.StatusFailed || tx.FailureCode() != FailureCodeProviderUnavailable {
		t.Errorf("transaction = %s/%s, want FAILED/%s", tx.Status(), tx.FailureCode(), FailureCodeProviderUnavailable)
	}
	h.assertCalls(t, 1, 1)
	h.assertPersisted(t, tx)
}
