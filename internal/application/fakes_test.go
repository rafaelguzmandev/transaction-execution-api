package application

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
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

// fakeProvider returns a fixed result and error, counts calls and keeps the
// request and context it received.
type fakeProvider struct {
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

func (p *fakeProvider) Execute(ctx context.Context, req ProviderRequest) (ProviderResult, error) {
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

func (p *fakeProvider) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// fakeRepository stores what Save receives. The first FailTimes calls fail
// with FailErr; later ones succeed. List reads from Rows.
type fakeRepository struct {
	FailTimes int
	FailErr   error
	Rows      []domain.Transaction
	ListErr   error
	// ListBlocks makes List wait until its context ends and return
	// ctx.Err(), like a query stuck in PostgreSQL that pgx cancels. It
	// gives up after 5 s so a missing deadline fails instead of hanging.
	ListBlocks bool
	log        *eventLog

	mu        sync.Mutex
	calls     int
	attempted []domain.Transaction
	saved     []domain.Transaction
	ctxErrs   []error
	deadlines []time.Time
	ctxValue  any

	listCalls     int
	listFilters   []ListFilter
	listPages     []Page
	listDeadlines []time.Time
}

func (r *fakeRepository) Save(ctx context.Context, tx domain.Transaction) error {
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

// List behaves like the real repository over Rows: it filters, orders by
// createdAt DESC, id DESC and applies the page window. It records the filter
// and page it received, and returns ListErr if set.
func (r *fakeRepository) List(ctx context.Context, f ListFilter, p Page) ([]domain.Transaction, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listCalls++
	r.listFilters = append(r.listFilters, f)
	r.listPages = append(r.listPages, p)
	dl, _ := ctx.Deadline()
	r.listDeadlines = append(r.listDeadlines, dl)
	if r.ListBlocks {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("fake query: %w", ctx.Err())
		case <-time.After(5 * time.Second):
			return nil, errors.New("fake query: the context never ended")
		}
	}
	if r.ListErr != nil {
		return nil, r.ListErr
	}

	var out []domain.Transaction
	for _, tx := range r.Rows {
		if (f.AccountID == "" || tx.AccountID() == f.AccountID) &&
			(f.Status == "" || tx.Status() == f.Status) &&
			(f.Type == "" || tx.Type() == f.Type) {
			out = append(out, tx)
		}
	}
	slices.SortFunc(out, func(a, b domain.Transaction) int {
		if c := b.CreatedAt().Compare(a.CreatedAt()); c != 0 {
			return c
		}
		return strings.Compare(b.ID(), a.ID())
	})
	if p.Offset >= len(out) {
		return nil, nil
	}
	out = out[p.Offset:]
	if len(out) > p.Limit {
		out = out[:p.Limit]
	}
	return out, nil
}

func (r *fakeRepository) Calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// fakeClock always returns the same instant.
type fakeClock struct {
	T     time.Time
	log   *eventLog
	calls int
}

func (c *fakeClock) Now() time.Time {
	c.log.add("clock")
	c.calls++
	return c.T
}

// fakeIDGenerator returns a fixed id and counts calls.
type fakeIDGenerator struct {
	ID    string
	log   *eventLog
	calls int
}

func (g *fakeIDGenerator) NewID() string {
	g.log.add("id")
	g.calls++
	return g.ID
}

// ctxKey carries a value through the parent context to check that the
// detached contexts keep values (request id for logs) while losing cancellation.
type ctxKey struct{}
