package application

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

var listBase = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

func ptr[T any](v T) *T { return &v }

// row builds a resolved transaction. minute orders the rows in time: a higher
// minute is newer, so it comes first.
func row(t *testing.T, id, account string, typ domain.Type, status domain.Status, minute int) domain.Transaction {
	t.Helper()
	tx, err := domain.NewTransaction(domain.NewTransactionParams{
		ID:        id,
		AccountID: account,
		Type:      typ,
		Amount:    money(t, "100.00"),
		Currency:  "MXN",
		CreatedAt: listBase.Add(time.Duration(minute) * time.Minute),
	})
	if err != nil {
		t.Fatalf("NewTransaction() error = %v", err)
	}
	switch status {
	case domain.StatusExecuted:
		tx, err = tx.MarkExecuted("txn-"+id, domain.Money(10_000), listBase)
	case domain.StatusRejected:
		tx, err = tx.MarkRejected("INSUFFICIENT_FUNDS", "Insufficient funds")
	case domain.StatusFailed:
		tx, err = tx.MarkFailed(FailureCodeProviderUnavailable, failureMessageUnavailable)
	case domain.StatusUnknown:
		tx, err = tx.MarkUnknown(FailureCodeProviderTimeout, failureMessageTimeout)
	}
	if err != nil {
		t.Fatalf("Mark %s error = %v", status, err)
	}
	return tx
}

// mixedRows has every combination of 2 accounts × 2 types × 4 statuses.
func mixedRows(t *testing.T) []domain.Transaction {
	t.Helper()
	var rows []domain.Transaction
	n := 0
	for _, acc := range []string{"ACC-A", "ACC-B"} {
		for _, typ := range []domain.Type{domain.TypeCredit, domain.TypeDebit} {
			for _, st := range []domain.Status{domain.StatusExecuted, domain.StatusRejected, domain.StatusFailed, domain.StatusUnknown} {
				n++
				rows = append(rows, row(t, fmt.Sprintf("id-%02d", n), acc, typ, st, n))
			}
		}
	}
	return rows
}

// numberedRows returns n EXECUTED rows of one account, id-01 being the oldest.
func numberedRows(t *testing.T, n int) []domain.Transaction {
	t.Helper()
	rows := make([]domain.Transaction, 0, n)
	for i := 1; i <= n; i++ {
		rows = append(rows, row(t, fmt.Sprintf("id-%02d", i), "ACC-A", domain.TypeCredit, domain.StatusExecuted, i))
	}
	return rows
}

func ids(txs []domain.Transaction) []string {
	out := make([]string, 0, len(txs))
	for _, tx := range txs {
		out = append(out, tx.ID())
	}
	return out
}

func runList(t *testing.T, repo *fakeRepository, q ListQuery) ListResult {
	t.Helper()
	res, err := NewList(repo, ListTimeout).List(context.Background(), q)
	if err != nil {
		t.Fatalf("List(%+v) error = %v, want nil", q, err)
	}
	return res
}

func TestList_FR10_AppliesDefaultsAndAsksForOneExtraRow(t *testing.T) {
	repo := &fakeRepository{}
	res := runList(t, repo, ListQuery{})

	if res.Page != 1 || res.Limit != 20 {
		t.Errorf("page, limit = %d, %d, want 1, 20", res.Page, res.Limit)
	}
	if want := (Page{Offset: 0, Limit: 21}); repo.listPages[0] != want {
		t.Errorf("repository page = %+v, want %+v", repo.listPages[0], want)
	}
	if repo.listFilters[0] != (ListFilter{}) {
		t.Errorf("repository filter = %+v, want no filters", repo.listFilters[0])
	}
}

func TestList_FR10_OffsetUsesRequestedLimitNotTheExtraRow(t *testing.T) {
	tests := []struct {
		page, limit int
		want        Page
	}{
		{1, 10, Page{Offset: 0, Limit: 11}},
		{2, 10, Page{Offset: 10, Limit: 11}},
		{3, 100, Page{Offset: 200, Limit: 101}},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("page=%d,limit=%d", tt.page, tt.limit), func(t *testing.T) {
			repo := &fakeRepository{}
			runList(t, repo, ListQuery{Page: ptr(tt.page), Limit: ptr(tt.limit)})
			if repo.listPages[0] != tt.want {
				t.Errorf("repository page = %+v, want %+v", repo.listPages[0], tt.want)
			}
		})
	}
}

func TestList_FR10_FiltersIndividually(t *testing.T) {
	tests := []struct {
		name  string
		query ListQuery
		want  []string
	}{
		{"accountId", ListQuery{AccountID: ptr("ACC-A")},
			[]string{"id-08", "id-07", "id-06", "id-05", "id-04", "id-03", "id-02", "id-01"}},
		{"type", ListQuery{Type: ptr(domain.TypeDebit)},
			[]string{"id-16", "id-15", "id-14", "id-13", "id-08", "id-07", "id-06", "id-05"}},
		{"status EXECUTED", ListQuery{Status: ptr(domain.StatusExecuted)}, []string{"id-13", "id-09", "id-05", "id-01"}},
		{"status REJECTED", ListQuery{Status: ptr(domain.StatusRejected)}, []string{"id-14", "id-10", "id-06", "id-02"}},
		{"status FAILED", ListQuery{Status: ptr(domain.StatusFailed)}, []string{"id-15", "id-11", "id-07", "id-03"}},
		{"status UNKNOWN", ListQuery{Status: ptr(domain.StatusUnknown)}, []string{"id-16", "id-12", "id-08", "id-04"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &fakeRepository{Rows: mixedRows(t)}
			res := runList(t, repo, tt.query)
			if got := ids(res.Items); !slices.Equal(got, tt.want) {
				t.Errorf("ids = %v, want %v", got, tt.want)
			}
			if res.HasNext {
				t.Errorf("HasNext = true, want false")
			}
		})
	}
}

func TestList_FR10_S14_CombinesFilters(t *testing.T) {
	tests := []struct {
		name  string
		query ListQuery
		want  ListFilter
		ids   []string
	}{
		{
			"accountId + status UNKNOWN + type",
			ListQuery{AccountID: ptr("ACC-B"), Status: ptr(domain.StatusUnknown), Type: ptr(domain.TypeCredit)},
			ListFilter{AccountID: "ACC-B", Status: domain.StatusUnknown, Type: domain.TypeCredit},
			[]string{"id-12"},
		},
		{
			"accountId + type",
			ListQuery{AccountID: ptr("ACC-A"), Type: ptr(domain.TypeCredit)},
			ListFilter{AccountID: "ACC-A", Type: domain.TypeCredit},
			[]string{"id-04", "id-03", "id-02", "id-01"},
		},
		{
			"status + type",
			ListQuery{Status: ptr(domain.StatusFailed), Type: ptr(domain.TypeDebit)},
			ListFilter{Status: domain.StatusFailed, Type: domain.TypeDebit},
			[]string{"id-15", "id-07"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &fakeRepository{Rows: mixedRows(t)}
			res := runList(t, repo, tt.query)
			if repo.listFilters[0] != tt.want {
				t.Errorf("repository filter = %+v, want %+v", repo.listFilters[0], tt.want)
			}
			if got := ids(res.Items); !slices.Equal(got, tt.ids) {
				t.Errorf("ids = %v, want %v", got, tt.ids)
			}
		})
	}
}

func TestList_FR10_NoResultsIsAnEmptyPage(t *testing.T) {
	tests := []struct {
		name  string
		rows  []domain.Transaction
		query ListQuery
	}{
		{"empty repository", nil, ListQuery{}},
		{"no match", mixedRows(t), ListQuery{AccountID: ptr("ACC-NONE")}},
		{"page past the end", numberedRows(t, 5), ListQuery{Page: ptr(2), Limit: ptr(5)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := runList(t, &fakeRepository{Rows: tt.rows}, tt.query)
			// Non-nil so the handler serializes "data": [] instead of null.
			if res.Items == nil || len(res.Items) != 0 {
				t.Errorf("Items = %#v, want an empty non-nil slice", res.Items)
			}
			if res.HasNext {
				t.Errorf("HasNext = true, want false")
			}
		})
	}
}

func TestList_FR10_S15_PaginatesWithoutOverlap(t *testing.T) {
	repo := &fakeRepository{Rows: numberedRows(t, 25)}
	tests := []struct {
		page    int
		wantIDs []string
		hasNext bool
	}{
		{1, []string{"id-25", "id-24", "id-23", "id-22", "id-21", "id-20", "id-19", "id-18", "id-17", "id-16"}, true},
		{2, []string{"id-15", "id-14", "id-13", "id-12", "id-11", "id-10", "id-09", "id-08", "id-07", "id-06"}, true},
		{3, []string{"id-05", "id-04", "id-03", "id-02", "id-01"}, false},
	}
	var seen []string
	for _, tt := range tests {
		t.Run(fmt.Sprintf("page=%d", tt.page), func(t *testing.T) {
			res := runList(t, repo, ListQuery{Page: ptr(tt.page), Limit: ptr(10)})
			got := ids(res.Items)
			if !slices.Equal(got, tt.wantIDs) {
				t.Errorf("ids = %v, want %v", got, tt.wantIDs)
			}
			if res.HasNext != tt.hasNext {
				t.Errorf("HasNext = %v, want %v", res.HasNext, tt.hasNext)
			}
			if res.Page != tt.page || res.Limit != 10 {
				t.Errorf("page, limit = %d, %d, want %d, 10", res.Page, res.Limit, tt.page)
			}
			seen = append(seen, got...)
		})
	}
	slices.Sort(seen)
	if len(slices.Compact(seen)) != 25 {
		t.Errorf("pages cover %d distinct rows, want 25", len(seen))
	}
}

func TestList_FR10_HasNextBoundaries(t *testing.T) {
	tests := []struct {
		name    string
		rows    int
		hasNext bool
		items   int
	}{
		{"fewer rows than limit", 9, false, 9},
		{"exactly limit rows", 10, false, 10},
		{"limit + 1 rows", 11, true, 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := runList(t, &fakeRepository{Rows: numberedRows(t, tt.rows)}, ListQuery{Limit: ptr(10)})
			if res.HasNext != tt.hasNext {
				t.Errorf("HasNext = %v, want %v", res.HasNext, tt.hasNext)
			}
			if len(res.Items) != tt.items {
				t.Errorf("len(Items) = %d, want %d", len(res.Items), tt.items)
			}
		})
	}
}

func TestList_FR10_KeepsRepositoryOrder(t *testing.T) {
	// Same createdAt for id-02 and id-03: the tie breaks by id DESC.
	rows := []domain.Transaction{
		row(t, "id-01", "ACC-A", domain.TypeCredit, domain.StatusExecuted, 1),
		row(t, "id-02", "ACC-A", domain.TypeCredit, domain.StatusUnknown, 5),
		row(t, "id-03", "ACC-A", domain.TypeDebit, domain.StatusFailed, 5),
		row(t, "id-04", "ACC-A", domain.TypeDebit, domain.StatusRejected, 3),
	}
	res := runList(t, &fakeRepository{Rows: rows}, ListQuery{})
	if got, want := ids(res.Items), []string{"id-03", "id-02", "id-04", "id-01"}; !slices.Equal(got, want) {
		t.Errorf("ids = %v, want %v (createdAt DESC, id DESC)", got, want)
	}
}

func TestList_FR10_S16_RejectsInvalidParameters(t *testing.T) {
	tests := []struct {
		name  string
		query ListQuery
		field string
	}{
		{"limit 0", ListQuery{Limit: ptr(0)}, "limit"},
		{"limit negative", ListQuery{Limit: ptr(-1)}, "limit"},
		{"limit 101", ListQuery{Limit: ptr(101)}, "limit"},
		{"page 0", ListQuery{Page: ptr(0)}, "page"},
		{"page negative", ListQuery{Page: ptr(-3)}, "page"},
		{"status FOO", ListQuery{Status: ptr(domain.Status("FOO"))}, "status"},
		{"status lowercase", ListQuery{Status: ptr(domain.Status("unknown"))}, "status"},
		{"status empty", ListQuery{Status: ptr(domain.Status(""))}, "status"},
		{"type lowercase", ListQuery{Type: ptr(domain.Type("debit"))}, "type"},
		{"type empty", ListQuery{Type: ptr(domain.Type(""))}, "type"},
		{"accountId empty", ListQuery{AccountID: ptr("")}, "accountId"},
		{"accountId with spaces", ListQuery{AccountID: ptr(" ACC-A")}, "accountId"},
		{"accountId too long", ListQuery{AccountID: ptr(strings.Repeat("a", 65))}, "accountId"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &fakeRepository{Rows: mixedRows(t)}
			_, err := NewList(repo, ListTimeout).List(context.Background(), tt.query)
			if got := listErrorFields(t, err); !slices.Equal(got, []string{tt.field}) {
				t.Errorf("fields = %v, want [%s]", got, tt.field)
			}
			if repo.listCalls != 0 {
				t.Errorf("repository calls = %d, want 0", repo.listCalls)
			}
		})
	}
}

func TestList_FR10_ReportsAllInvalidParameters(t *testing.T) {
	repo := &fakeRepository{}
	_, err := NewList(repo, ListTimeout).List(context.Background(), ListQuery{
		AccountID: ptr(""),
		Status:    ptr(domain.Status("FOO")),
		Type:      ptr(domain.Type("TRANSFER")),
		Page:      ptr(0),
		Limit:     ptr(101),
	})
	want := []string{"accountId", "status", "type", "page", "limit"}
	if got := listErrorFields(t, err); !slices.Equal(got, want) {
		t.Errorf("fields = %v, want %v", got, want)
	}
	if repo.listCalls != 0 {
		t.Errorf("repository calls = %d, want 0", repo.listCalls)
	}
}

func TestList_FR10_AcceptsLimitBounds(t *testing.T) {
	for _, limit := range []int{1, 100} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			res := runList(t, &fakeRepository{}, ListQuery{Limit: ptr(limit)})
			if res.Limit != limit {
				t.Errorf("Limit = %d, want %d", res.Limit, limit)
			}
		})
	}
}

func TestList_FR10_WrapsRepositoryError(t *testing.T) {
	_, err := NewList(&fakeRepository{ListErr: errDBDown}, ListTimeout).List(context.Background(), ListQuery{})
	if !errors.Is(err, errDBDown) {
		t.Fatalf("error = %v, want it to wrap %v", err, errDBDown)
	}
	var ve *domain.ValidationError
	if errors.As(err, &ve) {
		t.Errorf("error is a ValidationError, want a technical error (500)")
	}
}

func listErrorFields(t *testing.T, err error) []string {
	t.Helper()
	var ve *domain.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("error = %v, want *domain.ValidationError", err)
	}
	if !errors.Is(err, domain.ErrInvalidRequest) {
		t.Errorf("errors.Is(err, ErrInvalidRequest) = false, want true (400)")
	}
	fields := make([]string, 0, len(ve.Errors))
	for _, fe := range ve.Errors {
		if fe.Code != domain.CodeInvalidRequest || fe.Message == "" {
			t.Errorf("FieldError = %+v, want code INVALID_REQUEST and a message", fe)
		}
		fields = append(fields, fe.Field)
	}
	return fields
}

// H-01: page × limit is capped at MaxDepth, so no request can make
// PostgreSQL walk and discard more than MaxDepth rows with OFFSET.
func TestList_FR10_H01_RejectsPagesBeyondMaxDepth(t *testing.T) {
	tests := []struct {
		name  string
		query ListQuery
	}{
		{"limit 100, page 101", ListQuery{Page: ptr(101), Limit: ptr(100)}},
		{"default limit 20, page 501", ListQuery{Page: ptr(501)}},
		{"limit 3, page 3334 (10002 rows)", ListQuery{Page: ptr(3334), Limit: ptr(3)}},
		{"limit 1, page 10001", ListQuery{Page: ptr(10_001), Limit: ptr(1)}},
		{"huge page", ListQuery{Page: ptr(1_000_000_000)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &fakeRepository{}
			_, err := NewList(repo, ListTimeout).List(context.Background(), tt.query)
			if got := listErrorFields(t, err); !slices.Equal(got, []string{"page"}) {
				t.Errorf("fields = %v, want [page]", got)
			}
			if repo.listCalls != 0 {
				t.Errorf("repository calls = %d, want 0", repo.listCalls)
			}
		})
	}
}

// M-01: (page-1) × limit used to overflow int64 into a negative OFFSET that
// PostgreSQL rejected with a 500. The bound is checked by division, so no
// product is ever computed for an out-of-range page.
func TestList_FR10_M01_S16_RejectsOverflowingPage(t *testing.T) {
	for _, limit := range []int{1, 20, 100} {
		t.Run(fmt.Sprintf("page=MaxInt64,limit=%d", limit), func(t *testing.T) {
			repo := &fakeRepository{}
			_, err := NewList(repo, ListTimeout).List(context.Background(),
				ListQuery{Page: ptr(math.MaxInt64), Limit: ptr(limit)})
			if got := listErrorFields(t, err); !slices.Equal(got, []string{"page"}) {
				t.Errorf("fields = %v, want [page]", got)
			}
			if repo.listCalls != 0 {
				t.Errorf("repository calls = %d, want 0", repo.listCalls)
			}
		})
	}
}

// An invalid limit leaves the depth undefined: only limit is reported.
func TestList_FR10_H01_InvalidLimitIsReportedAloneWithHugePage(t *testing.T) {
	_, err := NewList(&fakeRepository{}, ListTimeout).List(context.Background(),
		ListQuery{Page: ptr(math.MaxInt64), Limit: ptr(0)})
	if got := listErrorFields(t, err); !slices.Equal(got, []string{"limit"}) {
		t.Errorf("fields = %v, want [limit]", got)
	}
}

func TestList_FR10_H01_AcceptsTheDeepestPage(t *testing.T) {
	tests := []struct {
		page, limit int
		want        Page
	}{
		{100, 100, Page{Offset: 9_900, Limit: 101}},
		{500, 20, Page{Offset: 9_980, Limit: 21}},
		{3_333, 3, Page{Offset: 9_996, Limit: 4}},
		{10_000, 1, Page{Offset: 9_999, Limit: 2}},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("page=%d,limit=%d", tt.page, tt.limit), func(t *testing.T) {
			repo := &fakeRepository{}
			runList(t, repo, ListQuery{Page: ptr(tt.page), Limit: ptr(tt.limit)})
			if repo.listPages[0] != tt.want {
				t.Errorf("repository page = %+v, want %+v", repo.listPages[0], tt.want)
			}
		})
	}
}

// M-01: invalid UTF-8 in accountId (accountId=%FF) is a 400, not a
// PostgreSQL encoding error turned into a 500.
func TestList_FR10_M01_S16_RejectsAccountIDWithInvalidUTF8(t *testing.T) {
	repo := &fakeRepository{}
	_, err := NewList(repo, ListTimeout).List(context.Background(), ListQuery{AccountID: ptr("acc\xff")})
	if got := listErrorFields(t, err); !slices.Equal(got, []string{"accountId"}) {
		t.Errorf("fields = %v, want [accountId]", got)
	}
	if repo.listCalls != 0 {
		t.Errorf("repository calls = %d, want 0", repo.listCalls)
	}
}

// H-01: the query gets its own deadline even when the caller has none (the
// request context of net/http never has one).
func TestList_FR10_H01_BoundsTheQueryWithItsOwnTimeout(t *testing.T) {
	repo := &fakeRepository{}
	const timeout = 300 * time.Millisecond

	if _, err := NewList(repo, timeout).List(context.Background(), ListQuery{}); err != nil {
		t.Fatalf("List() error = %v", err)
	}
	dl := repo.listDeadlines[0]
	if dl.IsZero() {
		t.Fatal("repository context has no deadline, want one")
	}
	// The call took far less than the timeout, so most of it must remain.
	if left := time.Until(dl); left <= 0 || left > timeout {
		t.Errorf("time left to the deadline = %v, want in (0, %v]", left, timeout)
	}
}

func TestList_FR10_H01_QueryTimeoutIsErrQueryTimeout(t *testing.T) {
	repo := &fakeRepository{ListBlocks: true}

	_, err := NewList(repo, 20*time.Millisecond).List(context.Background(), ListQuery{})

	if !errors.Is(err, ErrQueryTimeout) {
		t.Fatalf("error = %v, want ErrQueryTimeout", err)
	}
	var ve *domain.ValidationError
	if errors.As(err, &ve) {
		t.Errorf("error is a ValidationError, want a technical error")
	}
}

// A caller that goes away (client disconnect) cancels the query, but that is
// not a timeout of ours and must not be reported as one.
func TestList_FR10_H01_CancelledContextIsNotATimeout(t *testing.T) {
	repo := &fakeRepository{ListBlocks: true}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := NewList(repo, ListTimeout).List(ctx, ListQuery{})

	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want it to wrap context.Canceled", err)
	}
	if errors.Is(err, ErrQueryTimeout) {
		t.Errorf("error = %v, want it not to be ErrQueryTimeout", err)
	}
}

// A repository failure unrelated to the deadline stays a plain error.
func TestList_FR10_H01_RepositoryErrorIsNotATimeout(t *testing.T) {
	_, err := NewList(&fakeRepository{ListErr: errDBDown}, ListTimeout).List(context.Background(), ListQuery{})
	if errors.Is(err, ErrQueryTimeout) {
		t.Errorf("error = %v, want it not to be ErrQueryTimeout", err)
	}
}

func TestPageWindow_FR10_Offset(t *testing.T) {
	tests := []struct {
		page, limit int
		want        Page
	}{
		{1, 20, Page{Offset: 0, Limit: 21}},
		{2, 20, Page{Offset: 20, Limit: 21}},
		{3, 100, Page{Offset: 200, Limit: 101}},
	}
	for _, tt := range tests {
		if got := pageWindow(tt.page, tt.limit); got != tt.want {
			t.Errorf("pageWindow(%d, %d) = %+v, want %+v", tt.page, tt.limit, got, tt.want)
		}
	}
}
