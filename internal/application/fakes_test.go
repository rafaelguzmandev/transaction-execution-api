package application

import (
	"context"
	"sync"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// eventLog records the order in which the fakes are called, so tests can
// assert the flow of FR-02 (id → clock → provider → save).
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(e string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *eventLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// FakeProvider returns a fixed result and error, counts calls and keeps the
// request and context it received.
type FakeProvider struct {
	Result ProviderResult
	Err    error
	log    *eventLog

	mu       sync.Mutex
	calls    int
	requests []ProviderRequest
	ctxErr   error
	deadline time.Time
	hasDL    bool
	ctxValue any
}

func (p *FakeProvider) Execute(ctx context.Context, req ProviderRequest) (ProviderResult, error) {
	p.log.add("provider")
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.requests = append(p.requests, req)
	p.ctxErr = ctx.Err()
	p.deadline, p.hasDL = ctx.Deadline()
	p.ctxValue = ctx.Value(ctxKey{})
	return p.Result, p.Err
}

func (p *FakeProvider) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// FakeRepository stores what Save receives. The first FailTimes calls fail
// with FailErr; later ones succeed.
type FakeRepository struct {
	FailTimes int
	FailErr   error
	log       *eventLog

	mu        sync.Mutex
	calls     int
	attempted []domain.Transaction
	saved     []domain.Transaction
	ctxErrs   []error
	deadlines []time.Time
	ctxValue  any
}

func (r *FakeRepository) Save(ctx context.Context, tx domain.Transaction) error {
	r.log.add("save")
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.attempted = append(r.attempted, tx)
	r.ctxErrs = append(r.ctxErrs, ctx.Err())
	dl, _ := ctx.Deadline()
	r.deadlines = append(r.deadlines, dl)
	r.ctxValue = ctx.Value(ctxKey{})
	if r.calls <= r.FailTimes {
		return r.FailErr
	}
	r.saved = append(r.saved, tx)
	return nil
}

// List is not used by Execute; T09 gives it behavior.
func (r *FakeRepository) List(context.Context, ListFilter, Page) ([]domain.Transaction, error) {
	return nil, nil
}

func (r *FakeRepository) Calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// FakeClock always returns the same instant.
type FakeClock struct {
	T     time.Time
	log   *eventLog
	calls int
}

func (c *FakeClock) Now() time.Time {
	c.log.add("clock")
	c.calls++
	return c.T
}

// FakeIDGenerator returns a fixed id and counts calls.
type FakeIDGenerator struct {
	ID    string
	log   *eventLog
	calls int
}

func (g *FakeIDGenerator) NewID() string {
	g.log.add("id")
	g.calls++
	return g.ID
}

// ctxKey carries a value through the parent context to check that the
// detached contexts keep values (request id for logs) while losing cancellation.
type ctxKey struct{}
