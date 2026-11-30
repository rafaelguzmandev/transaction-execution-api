package provider

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sony/gobreaker/v2"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
)

// answer is what one exchange with the provider produced: the classified
// result or error plus the HTTP status of the complete answer (0 if none).
type answer struct {
	res    application.ProviderResult
	status int
	err    error
}

var (
	approvedResult = application.ProviderResult{Outcome: application.OutcomeApproved, TransactionID: "txn-789"}
	rejectedResult = application.ProviderResult{Outcome: application.OutcomeRejected, Code: "INSUFFICIENT_FUNDS"}

	answerApproved    = answer{res: approvedResult, status: http.StatusOK}
	answerRejected4xx = answer{res: rejectedResult, status: http.StatusUnprocessableEntity}
	answerRejected5xx = answer{res: rejectedResult, status: http.StatusInternalServerError}
	answerTimeout     = answer{err: application.ErrProviderTimeout}
	answerUnavailable = answer{err: application.ErrProviderUnavailable}
)

func invalidAnswer(status int) answer {
	return answer{status: status, err: &application.InvalidResponseError{Err: errors.New("bad body")}}
}

// fakeExchanger stands in for the Client: it returns the current answer and
// counts the calls. When gate is set, each call blocks until it is closed,
// so a test can hold probes in flight.
type fakeExchanger struct {
	mu      sync.Mutex
	answer  answer
	calls   int
	gate    chan struct{}
	entered chan struct{}
}

func (f *fakeExchanger) exchange(_ context.Context, _ application.ProviderRequest) (application.ProviderResult, int, error) {
	f.mu.Lock()
	f.calls++
	a, gate, entered := f.answer, f.gate, f.entered
	f.mu.Unlock()
	if gate != nil {
		entered <- struct{}{}
		<-gate
	}
	return a.res, a.status, a.err
}

func (f *fakeExchanger) set(a answer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer = a
}

func (f *fakeExchanger) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

const planOpenTimeout = 30 * time.Second

// shortOpenTimeout lets the half-open tests run in real time: gobreaker
// reads the wall clock and has no clock seam. It is long enough for the
// assertions made right after opening, short enough to keep tests fast.
const shortOpenTimeout = 100 * time.Millisecond

func newTestBreaker(t *testing.T, openTimeout time.Duration) (*Breaker, *fakeExchanger, *bytes.Buffer) {
	t.Helper()
	fake := &fakeExchanger{answer: answerApproved}
	var logs bytes.Buffer
	b, err := newBreaker(fake, BreakerConfig{
		FailureRatio: 0.5,
		OpenTimeout:  openTimeout,
		Logger:       slog.New(slog.NewJSONHandler(&logs, nil)),
	})
	if err != nil {
		t.Fatalf("newBreaker: %v", err)
	}
	return b, fake, &logs
}

// callWith runs one request through the breaker with the given answer.
func (b *Breaker) callWith(t *testing.T, fake *fakeExchanger, a answer) (application.ProviderResult, error) {
	t.Helper()
	fake.set(a)
	return b.Execute(t.Context(), testRequest)
}

// waitForState polls the breaker until it reaches want. Reading the state is
// what moves an expired open breaker to half-open in gobreaker.
func waitForState(t *testing.T, b *Breaker, want gobreaker.State) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second) //nolint:forbidigo // test-only polling bound; gobreaker itself runs on the wall clock.
	for b.cb.State() != want {
		if time.Now().After(deadline) { //nolint:forbidigo // see above.
			t.Fatalf("breaker state = %v, want %v", b.cb.State(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func assertCircuitOpen(t *testing.T, res application.ProviderResult, err error, wantRetryAfter time.Duration) {
	t.Helper()
	var open *application.CircuitOpenError
	if !errors.As(err, &open) {
		t.Fatalf("error = %v, want *application.CircuitOpenError", err)
	}
	if !errors.Is(err, application.ErrProviderUnavailable) {
		t.Errorf("error = %v, want errors.Is ErrProviderUnavailable (P-13 is FAILED)", err)
	}
	assertOnlySentinel(t, err, application.ErrProviderUnavailable)
	if open.RetryAfter != wantRetryAfter {
		t.Errorf("RetryAfter = %v, want %v", open.RetryAfter, wantRetryAfter)
	}
	if res != (application.ProviderResult{}) {
		t.Errorf("result = %+v, want zero", res)
	}
}

// The opening rules of plan §8, as sequences of answers:
// S = 200 APPROVED, R = 422 REJECTED, F = a provider failure.
func TestBreaker_NFR02_OpeningRules(t *testing.T) {
	tests := []struct {
		name     string
		sequence string
		want     gobreaker.State
	}{
		{"4 consecutive failures stay closed", "FFFF", gobreaker.StateClosed},
		{"5 consecutive failures open", "FFFFF", gobreaker.StateOpen},
		{"a success resets the streak", "FFFFSFFFF", gobreaker.StateClosed},
		{"19 requests at 53% failures stay closed", strings.Repeat("FS", 9) + "F", gobreaker.StateClosed},
		{"20 requests at 50% failures open", strings.Repeat("SF", 10), gobreaker.StateOpen},
		{"20 requests at 45% failures stay closed", "SSS" + strings.Repeat("FS", 8) + "F", gobreaker.StateClosed},
		{"rejections never count", strings.Repeat("R", 30), gobreaker.StateClosed},
		{"rejections do not break a streak of failures", "FFRRFFRF", gobreaker.StateClosed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, fake, _ := newTestBreaker(t, planOpenTimeout)
			answers := map[rune]answer{'S': answerApproved, 'R': answerRejected4xx, 'F': answerTimeout}

			for _, step := range tt.sequence {
				_, _ = b.callWith(t, fake, answers[step])
			}

			if got := b.cb.State(); got != tt.want {
				t.Errorf("state after %q = %v, want %v", tt.sequence, got, tt.want)
			}
			if fake.callCount() != len(tt.sequence) {
				t.Errorf("provider calls = %d, want %d (all of them before opening)", fake.callCount(), len(tt.sequence))
			}
		})
	}
}

// P-13: once open, a request fails fast as FAILED without reaching the
// provider, and carries the Retry-After the handler answers with.
func TestBreaker_S06_P13_OpenBreakerFailsFastWithoutCallingTheProvider(t *testing.T) {
	b, fake, logs := newTestBreaker(t, planOpenTimeout)
	for range breakerConsecutiveFailures {
		_, _ = b.callWith(t, fake, answerUnavailable)
	}

	res, err := b.callWith(t, fake, answerApproved)

	assertCircuitOpen(t, res, err, planOpenTimeout)
	if got := fake.callCount(); got != breakerConsecutiveFailures {
		t.Errorf("provider calls = %d, want %d: an open breaker must not call it", got, breakerConsecutiveFailures)
	}
	if !strings.Contains(logs.String(), `"msg":"circuit breaker state changed"`) ||
		!strings.Contains(logs.String(), `"from":"closed","to":"open"`) {
		t.Errorf("logs do not record the transition to open:\n%s", logs.String())
	}
}

// The "breaker" column of spec §6.3. The answer itself always passes through
// unchanged: the breaker only observes it.
func TestBreaker_NFR02_ClassifiesAnswersLikeTheSpecMatrix(t *testing.T) {
	tests := []struct {
		name        string
		answer      answer
		wantFailure bool
	}{
		{"P-01 200 APPROVED is a success", answerApproved, false},
		{"P-02/P-03/P-04 invalid 2xx is a failure", invalidAnswer(http.StatusOK), true},
		{"P-05 4xx REJECTED is a healthy provider", answerRejected4xx, false},
		{"P-06 5xx REJECTED is a failure", answerRejected5xx, true},
		{"P-07/P-08 invalid 4xx is a healthy provider", invalidAnswer(http.StatusNotFound), false},
		{"P-07/P-08 invalid 5xx is a failure", invalidAnswer(http.StatusBadGateway), true},
		{"P-09 3xx is a failure", invalidAnswer(http.StatusFound), true},
		{"P-09 1xx is a failure", invalidAnswer(http.StatusSwitchingProtocols), true},
		{"P-10 timeout is a failure", answerTimeout, true},
		{"P-11 cut after sending is a failure", invalidAnswer(0), true},
		{"P-12 connection error is a failure", answerUnavailable, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, fake, _ := newTestBreaker(t, planOpenTimeout)

			res, err := b.callWith(t, fake, tt.answer)

			if res != tt.answer.res {
				t.Errorf("result = %+v, want %+v unchanged", res, tt.answer.res)
			}
			if !errors.Is(err, tt.answer.err) || (err == nil) != (tt.answer.err == nil) {
				t.Errorf("error = %v, want %v unchanged", err, tt.answer.err)
			}
			counts := b.cb.Counts()
			if got := counts.TotalFailures == 1; got != tt.wantFailure {
				t.Errorf("counted as failure = %v, want %v (counts %+v)", got, tt.wantFailure, counts)
			}
			if counts.Requests != 1 || counts.TotalFailures+counts.TotalSuccesses != 1 {
				t.Errorf("counts = %+v, want exactly one request counted once", counts)
			}
		})
	}
}

// openThenHalfOpen trips the breaker and waits until its open period ends.
func openThenHalfOpen(t *testing.T, b *Breaker, fake *fakeExchanger) {
	t.Helper()
	for range breakerConsecutiveFailures {
		_, _ = b.callWith(t, fake, answerTimeout)
	}
	if got := b.cb.State(); got != gobreaker.StateOpen {
		t.Fatalf("state = %v, want open", got)
	}
	waitForState(t, b, gobreaker.StateHalfOpen)
}

func TestBreaker_NFR02_HalfOpenClosesAfterThreeSuccessfulProbes(t *testing.T) {
	b, fake, logs := newTestBreaker(t, shortOpenTimeout)
	openThenHalfOpen(t, b, fake)

	for probe := 1; probe <= breakerHalfOpenProbes; probe++ {
		res, err := b.callWith(t, fake, answerApproved)
		if err != nil || res != approvedResult {
			t.Fatalf("probe %d = (%+v, %v), want the provider answer", probe, res, err)
		}
		want := gobreaker.StateHalfOpen
		if probe == breakerHalfOpenProbes {
			want = gobreaker.StateClosed
		}
		if got := b.cb.State(); got != want {
			t.Fatalf("state after probe %d = %v, want %v", probe, got, want)
		}
	}

	// Recovered: requests reach the provider again.
	before := fake.callCount()
	if _, err := b.callWith(t, fake, answerApproved); err != nil {
		t.Fatalf("Execute after closing: %v", err)
	}
	if fake.callCount() != before+1 {
		t.Error("the provider was not called after the breaker closed")
	}
	if !strings.Contains(logs.String(), `"from":"half-open","to":"closed"`) {
		t.Errorf("logs do not record the transition to closed:\n%s", logs.String())
	}
}

func TestBreaker_NFR02_RejectionIsAHealthyProbe(t *testing.T) {
	b, fake, _ := newTestBreaker(t, shortOpenTimeout)
	openThenHalfOpen(t, b, fake)

	for range breakerHalfOpenProbes {
		if _, err := b.callWith(t, fake, answerRejected4xx); err != nil {
			t.Fatalf("probe: %v", err)
		}
	}

	if got := b.cb.State(); got != gobreaker.StateClosed {
		t.Errorf("state = %v, want closed: a 4xx rejection proves the provider is healthy", got)
	}
}

func TestBreaker_NFR02_FailedProbeReopens(t *testing.T) {
	b, fake, _ := newTestBreaker(t, shortOpenTimeout)
	openThenHalfOpen(t, b, fake)

	if _, err := b.callWith(t, fake, answerRejected5xx); err != nil {
		t.Fatalf("probe: %v, want the 5xx rejection passed through", err)
	}
	if got := b.cb.State(); got != gobreaker.StateOpen {
		t.Fatalf("state = %v, want open again after a failed probe", got)
	}

	calls := fake.callCount()
	res, err := b.callWith(t, fake, answerApproved)
	assertCircuitOpen(t, res, err, shortOpenTimeout)
	if fake.callCount() != calls {
		t.Error("the provider was called while the breaker was open again")
	}
}

// P-13 "half-open sin cupo": only 3 probes may be in flight; a 4th request
// fails fast like an open breaker, but with a short Retry-After: the probes
// end within one provider call, not after a whole open timeout.
func TestBreaker_S06_P13_HalfOpenWithoutQuotaFailsFast(t *testing.T) {
	b, fake, _ := newTestBreaker(t, shortOpenTimeout)
	openThenHalfOpen(t, b, fake)

	fake.mu.Lock()
	fake.answer = answerApproved
	fake.gate = make(chan struct{})
	fake.entered = make(chan struct{}, breakerHalfOpenProbes)
	gate := fake.gate
	fake.mu.Unlock()

	var wg sync.WaitGroup
	errs := make(chan error, breakerHalfOpenProbes)
	for range breakerHalfOpenProbes {
		wg.Go(func() {
			_, err := b.Execute(context.Background(), testRequest)
			errs <- err
		})
	}
	for range breakerHalfOpenProbes {
		<-fake.entered
	}
	calls := fake.callCount()

	res, err := b.Execute(t.Context(), testRequest)

	assertCircuitOpen(t, res, err, halfOpenRetryAfter)
	if fake.callCount() != calls {
		t.Error("a request beyond the half-open quota reached the provider")
	}

	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("probe error = %v, want nil", err)
		}
	}
	if got := b.cb.State(); got != gobreaker.StateClosed {
		t.Errorf("state = %v, want closed after 3 successful probes", got)
	}
}

// The breaker wraps the whole call: a connection error retried once by the
// client is still one failure. If it wrapped each attempt, the 3rd request
// (6 dials) would already find it open.
func TestBreaker_S05_P12_WrapsTheConnectionRetryAsOneFailure(t *testing.T) {
	tc := newTestClient(t, "http://"+closedAddr(t), time.Second, nil)
	b, err := NewBreaker(tc.Client, BreakerConfig{FailureRatio: 0.5, OpenTimeout: planOpenTimeout})
	if err != nil {
		t.Fatalf("NewBreaker: %v", err)
	}

	for i := range breakerConsecutiveFailures {
		_, err := b.Execute(t.Context(), testRequest)
		if !errors.Is(err, application.ErrProviderUnavailable) {
			t.Fatalf("request %d error = %v, want ErrProviderUnavailable", i+1, err)
		}
		var open *application.CircuitOpenError
		if errors.As(err, &open) {
			t.Fatalf("request %d hit an open breaker; it must open only after %d requests", i+1, breakerConsecutiveFailures)
		}
	}
	if got, want := tc.dials.Load(), int32(2*breakerConsecutiveFailures); got != want {
		t.Fatalf("dials = %d, want %d (1 try + 1 retry per request)", got, want)
	}

	res, err := b.Execute(t.Context(), testRequest)

	assertCircuitOpen(t, res, err, planOpenTimeout)
	if got, want := tc.dials.Load(), int32(2*breakerConsecutiveFailures); got != want {
		t.Errorf("dials = %d, want still %d: an open breaker must not dial", got, want)
	}
}

// End to end through the real client: the HTTP status decides, not whether
// the client returned an error. A 5xx REJECTED is a valid answer (P-06) but
// a sick provider; a 4xx REJECTED is a healthy one (P-05).
func TestBreaker_NFR02_RealClientCountsByHTTPStatus(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		requests int32
		wantOpen bool
	}{
		{"P-05 422 REJECTED never opens", http.StatusUnprocessableEntity, 10, false},
		{"P-06 500 REJECTED opens after 5", http.StatusInternalServerError, breakerConsecutiveFailures, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fp := newFakeProvider(t, reply(tt.status, rejectedBody))
			tc := newTestClient(t, fp.srv.URL, time.Second, nil)
			b, err := NewBreaker(tc.Client, BreakerConfig{FailureRatio: 0.5, OpenTimeout: planOpenTimeout})
			if err != nil {
				t.Fatalf("NewBreaker: %v", err)
			}

			for i := range tt.requests {
				res, err := b.Execute(t.Context(), testRequest)
				if err != nil || res.Outcome != application.OutcomeRejected {
					t.Fatalf("request %d = (%+v, %v), want the REJECTED answer", i+1, res, err)
				}
			}
			_, err = b.Execute(t.Context(), testRequest)

			var open *application.CircuitOpenError
			if got := errors.As(err, &open); got != tt.wantOpen {
				t.Errorf("breaker open = %v, want %v (error %v)", got, tt.wantOpen, err)
			}
			wantHits := tt.requests + 1
			if tt.wantOpen {
				wantHits = tt.requests
			}
			if got := fp.hits.Load(); got != wantHits {
				t.Errorf("provider hits = %d, want %d", got, wantHits)
			}
		})
	}
}

func TestNewBreaker_NFR02_RejectsInvalidConfig(t *testing.T) {
	tests := []struct {
		name string
		cfg  BreakerConfig
	}{
		{"zero ratio", BreakerConfig{FailureRatio: 0, OpenTimeout: time.Second}},
		{"negative ratio", BreakerConfig{FailureRatio: -0.1, OpenTimeout: time.Second}},
		{"ratio above 1", BreakerConfig{FailureRatio: 1.5, OpenTimeout: time.Second}},
		{"NaN ratio", BreakerConfig{FailureRatio: math.NaN(), OpenTimeout: time.Second}},
		{"zero open timeout", BreakerConfig{FailureRatio: 0.5}},
		{"negative open timeout", BreakerConfig{FailureRatio: 0.5, OpenTimeout: -time.Second}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := newBreaker(&fakeExchanger{}, tt.cfg); err == nil {
				t.Error("newBreaker error = nil, want an error")
			}
		})
	}
}

// The fixed thresholds are the plan §8 values; the configurable ones come
// from BREAKER_FAILURE_RATIO and BREAKER_OPEN_TIMEOUT.
func TestBreaker_NFR02_ThresholdsAreThePlanValues(t *testing.T) {
	if breakerConsecutiveFailures != 5 || breakerMinRequests != 20 ||
		breakerInterval != 60*time.Second || breakerHalfOpenProbes != 3 {
		t.Errorf("thresholds = %d consecutive, %d requests, %v window, %d probes; want 5, 20, 60s, 3",
			breakerConsecutiveFailures, breakerMinRequests, breakerInterval, breakerHalfOpenProbes)
	}
}
