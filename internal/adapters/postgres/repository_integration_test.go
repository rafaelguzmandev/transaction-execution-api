//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/adapters/postgres"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// baseTime is a fixed instant with microsecond precision, the precision
// PostgreSQL keeps.
var baseTime = time.Date(2026, 11, 29, 10, 0, 0, 123456000, time.UTC)

// txSpec describes a transaction to build for a test; the zero value of each
// optional field means "absent".
type txSpec struct {
	id          string
	accountID   string
	txType      domain.Type
	amount      domain.Money
	description *string
	createdAt   time.Time
	status      domain.Status

	providerTxID string
	balance      domain.Money
	executedAt   time.Time
	failureCode  string
	failureMsg   string
}

// build creates the transaction through the domain API, the same way the
// Execute use case does.
func (s txSpec) build(t *testing.T) domain.Transaction {
	t.Helper()
	if s.accountID == "" {
		s.accountID = "acc-1"
	}
	if s.txType == "" {
		s.txType = domain.TypeCredit
	}
	if s.amount == 0 {
		s.amount = 150000
	}
	if s.createdAt.IsZero() {
		s.createdAt = baseTime
	}
	amount := s.amount
	tx, err := domain.NewTransaction(domain.NewTransactionParams{
		ID:          s.id,
		AccountID:   s.accountID,
		Type:        s.txType,
		Amount:      &amount,
		Currency:    "MXN",
		Description: s.description,
		CreatedAt:   s.createdAt,
	})
	if err != nil {
		t.Fatalf("NewTransaction: %v", err)
	}
	switch s.status {
	case domain.StatusExecuted, "":
		providerTxID := s.providerTxID
		if providerTxID == "" {
			providerTxID = "prov-" + s.id
		}
		tx, err = tx.MarkExecuted(providerTxID, s.balance, s.executedAt)
	case domain.StatusRejected:
		tx, err = tx.MarkRejected(s.failureCode, s.failureMsg)
	case domain.StatusFailed:
		tx, err = tx.MarkFailed(s.failureCode, s.failureMsg)
	case domain.StatusUnknown:
		tx, err = tx.MarkUnknown(s.failureCode, s.failureMsg)
	}
	if err != nil {
		t.Fatalf("mark %s: %v", s.status, err)
	}
	return tx
}

func ptr[T any](v T) *T { return &v }

// assertSameTransaction compares every observable field of two transactions.
func assertSameTransaction(t *testing.T, got, want domain.Transaction) {
	t.Helper()
	gotDesc, gotHasDesc := got.Description()
	wantDesc, wantHasDesc := want.Description()
	gotBal, gotHasBal := got.BalanceAfter()
	wantBal, wantHasBal := want.BalanceAfter()
	gotExec, gotHasExec := got.ProviderExecutedAt()
	wantExec, wantHasExec := want.ProviderExecutedAt()

	checks := []struct {
		field     string
		got, want any
	}{
		{"id", got.ID(), want.ID()},
		{"accountId", got.AccountID(), want.AccountID()},
		{"type", got.Type(), want.Type()},
		{"amount", got.Amount(), want.Amount()},
		{"currency", got.Currency(), want.Currency()},
		{"description", gotDesc, wantDesc},
		{"hasDescription", gotHasDesc, wantHasDesc},
		{"createdAt", got.CreatedAt(), want.CreatedAt()},
		{"status", got.Status(), want.Status()},
		{"providerTransactionId", got.ProviderTransactionID(), want.ProviderTransactionID()},
		{"balanceAfter", gotBal, wantBal},
		{"hasBalanceAfter", gotHasBal, wantHasBal},
		{"providerExecutedAt", gotExec, wantExec},
		{"hasProviderExecutedAt", gotHasExec, wantHasExec},
		{"failureCode", got.FailureCode(), want.FailureCode()},
		{"failureMessage", got.FailureMessage(), want.FailureMessage()},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.field, c.got, c.want)
		}
	}
	if got.CreatedAt().Location() != time.UTC {
		t.Errorf("createdAt location = %v, want UTC", got.CreatedAt().Location())
	}
}

func save(t *testing.T, repo *postgres.TransactionRepository, txs ...domain.Transaction) {
	t.Helper()
	for _, tx := range txs {
		if err := repo.Save(context.Background(), tx); err != nil {
			t.Fatalf("Save(%s): %v", tx.ID(), err)
		}
	}
}

func listIDs(t *testing.T, repo *postgres.TransactionRepository, f application.ListFilter, p application.Page) []string {
	t.Helper()
	txs, err := repo.List(context.Background(), f, p)
	if err != nil {
		t.Fatalf("List(%+v, %+v): %v", f, p, err)
	}
	ids := make([]string, 0, len(txs))
	for _, tx := range txs {
		ids = append(ids, tx.ID())
	}
	return ids
}

func TestRepository_FR08_RoundTripsEveryStatus(t *testing.T) {
	resetTable(t)
	repo := postgres.NewTransactionRepository(testPool)

	tests := []struct {
		name string
		spec txSpec
	}{
		{"EXECUTED with every optional field", txSpec{
			description: ptr("Pago de servicio"), amount: 150075,
			status: domain.StatusExecuted, providerTxID: "prov-123",
			balance: 850000, executedAt: baseTime.Add(time.Second),
		}},
		{"EXECUTED with negative balance and no executedAt", txSpec{
			txType: domain.TypeDebit, status: domain.StatusExecuted,
			providerTxID: "prov-456", balance: -2500,
		}},
		{"EXECUTED with a CREDIT far above the debit limit", txSpec{
			amount: 1_000_000_000_00, status: domain.StatusExecuted,
			providerTxID: "prov-789", balance: 1_000_000_000_00,
		}},
		{"REJECTED with message", txSpec{
			txType: domain.TypeDebit, status: domain.StatusRejected,
			failureCode: "INSUFFICIENT_FUNDS", failureMsg: "Account balance is insufficient",
		}},
		{"REJECTED without message", txSpec{
			status: domain.StatusRejected, failureCode: "INSUFFICIENT_FUNDS",
		}},
		{"FAILED", txSpec{
			description: ptr(""), status: domain.StatusFailed,
			failureCode: "PROVIDER_UNAVAILABLE", failureMsg: "provider unreachable",
		}},
		{"UNKNOWN", txSpec{
			status: domain.StatusUnknown, failureCode: "PROVIDER_TIMEOUT",
			failureMsg: "provider did not answer in time",
		}},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// A distinct account per case so List returns only this row.
			tc.spec.id = uuidN(i + 1)
			tc.spec.accountID = "acc-roundtrip-" + tc.spec.id
			want := tc.spec.build(t)
			save(t, repo, want)

			got, err := repo.List(context.Background(),
				application.ListFilter{AccountID: want.AccountID()}, application.Page{Limit: 10})
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("List returned %d rows, want 1", len(got))
			}
			assertSameTransaction(t, got[0], want)
		})
	}
}

func TestRepository_FR08_PersistsMoneyInCentsAndAbsentOptionalsAsNull(t *testing.T) {
	resetTable(t)
	repo := postgres.NewTransactionRepository(testPool)
	executed := txSpec{id: uuidN(1), amount: 150075, balance: -2500, status: domain.StatusExecuted}.build(t)
	rejected := txSpec{id: uuidN(2), status: domain.StatusRejected, failureCode: "INSUFFICIENT_FUNDS"}.build(t)
	withEmptyDesc := txSpec{id: uuidN(3), description: ptr(""), status: domain.StatusExecuted}.build(t)
	save(t, repo, executed, rejected, withEmptyDesc)

	type row struct {
		amount, balance                   *int64
		desc, provTxID, failCode, failMsg *string
		executedAt                        *time.Time
	}
	read := func(id string) row {
		t.Helper()
		var r row
		err := testPool.QueryRow(context.Background(), `
			SELECT amount_cents, balance_after_cents, description, provider_transaction_id,
			       failure_code, failure_message, provider_executed_at
			FROM transactions WHERE id = $1`, id).
			Scan(&r.amount, &r.balance, &r.desc, &r.provTxID, &r.failCode, &r.failMsg, &r.executedAt)
		if err != nil {
			t.Fatalf("select %s: %v", id, err)
		}
		return r
	}

	t.Run("EXECUTED stores cents and NULL for absent optionals", func(t *testing.T) {
		r := read(executed.ID())
		if r.amount == nil || *r.amount != 150075 {
			t.Errorf("amount_cents = %v, want 150075", r.amount)
		}
		if r.balance == nil || *r.balance != -2500 {
			t.Errorf("balance_after_cents = %v, want -2500", r.balance)
		}
		if r.desc != nil || r.executedAt != nil || r.failCode != nil || r.failMsg != nil {
			t.Errorf("description, provider_executed_at, failure_code, failure_message = %v, %v, %v, %v; want all NULL",
				r.desc, r.executedAt, r.failCode, r.failMsg)
		}
	})
	t.Run("REJECTED without message stores NULL provider data and message", func(t *testing.T) {
		r := read(rejected.ID())
		if r.provTxID != nil || r.balance != nil || r.failMsg != nil {
			t.Errorf("provider_transaction_id, balance_after_cents, failure_message = %v, %v, %v; want all NULL",
				r.provTxID, r.balance, r.failMsg)
		}
	})
	t.Run("an empty description is stored as empty, not NULL", func(t *testing.T) {
		r := read(withEmptyDesc.ID())
		if r.desc == nil || *r.desc != "" {
			t.Errorf("description = %v, want empty string", r.desc)
		}
	})
}

func TestRepository_FR08_SaveIsIdempotentOnID(t *testing.T) {
	resetTable(t)
	repo := postgres.NewTransactionRepository(testPool)
	first := txSpec{id: uuidN(1), status: domain.StatusExecuted, providerTxID: "prov-first"}.build(t)
	// Same id, different content: a retry never overwrites what was saved.
	retry := txSpec{id: uuidN(1), status: domain.StatusUnknown,
		failureCode: "PROVIDER_TIMEOUT", failureMsg: "timeout"}.build(t)

	save(t, repo, first, first, retry)

	var n int
	if err := testPool.QueryRow(context.Background(),
		"SELECT count(*) FROM transactions WHERE id = $1", first.ID()).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("rows with id %s = %d, want 1", first.ID(), n)
	}
	got, err := repo.List(context.Background(), application.ListFilter{}, application.Page{Limit: 10})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	assertSameTransaction(t, got[0], first)
}

func TestRepository_FR08_SaveRejectsUnresolvedTransaction(t *testing.T) {
	resetTable(t)
	repo := postgres.NewTransactionRepository(testPool)
	amount := domain.Money(150000)
	unresolved, err := domain.NewTransaction(domain.NewTransactionParams{
		ID: uuidN(1), AccountID: "acc-1", Type: domain.TypeCredit,
		Amount: &amount, Currency: "MXN", CreatedAt: baseTime,
	})
	if err != nil {
		t.Fatalf("NewTransaction: %v", err)
	}

	// The table's CHECK constraints reject the empty status.
	var pgErr *pgconn.PgError
	if err := repo.Save(context.Background(), unresolved); !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("Save of an unresolved transaction: err = %v, want check_violation (23514)", err)
	}
	got := listIDs(t, repo, application.ListFilter{}, application.Page{Limit: 10})
	if len(got) != 0 {
		t.Fatalf("rows after failed Save = %v, want none", got)
	}
}

// TestSchema_FR08_RejectsIncoherentRows inserts rows the domain can never
// build, to prove the database enforces the structural invariants on its own.
func TestSchema_FR08_RejectsIncoherentRows(t *testing.T) {
	resetTable(t)
	const insert = `
		INSERT INTO transactions (id, account_id, type, amount_cents, currency, status,
			provider_transaction_id, balance_after_cents, failure_code, failure_message, created_at)
		VALUES ($1, 'acc-1', $2, $3, 'MXN', $4, $5, $6, $7,
			-- A message only where the domain requires one, so each row breaks
			-- just the constraint under test (M-05).
			CASE WHEN $4::text = 'EXECUTED' THEN NULL ELSE 'm' END, $8)`

	tests := []struct {
		name       string
		txType     string
		amount     int64
		status     string
		provTxID   *string
		balance    *int64
		failCode   *string
		constraint string
	}{
		{"EXECUTED without provider transaction id", "CREDIT", 100, "EXECUTED", nil, ptr[int64](0), nil, "chk_tx_outcome"},
		{"EXECUTED without balance", "CREDIT", 100, "EXECUTED", ptr("p"), nil, nil, "chk_tx_outcome"},
		{"EXECUTED with failure code", "CREDIT", 100, "EXECUTED", ptr("p"), ptr[int64](0), ptr("X"), "chk_tx_outcome"},
		{"REJECTED with provider transaction id", "CREDIT", 100, "REJECTED", ptr("p"), nil, ptr("X"), "chk_tx_outcome"},
		{"FAILED with balance", "CREDIT", 100, "FAILED", nil, ptr[int64](0), ptr("X"), "chk_tx_outcome"},
		{"UNKNOWN without failure code", "CREDIT", 100, "UNKNOWN", nil, nil, nil, "chk_tx_outcome"},
		{"status outside the four", "CREDIT", 100, "PENDING", nil, nil, ptr("X"), "transactions_status_check"},
		{"type outside CREDIT/DEBIT", "TRANSFER", 100, "FAILED", nil, nil, ptr("X"), "transactions_type_check"},
		{"zero amount", "CREDIT", 0, "FAILED", nil, nil, ptr("X"), "transactions_amount_cents_check"},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := testPool.Exec(context.Background(), insert, uuidN(i+1), tc.txType, tc.amount,
				tc.status, tc.provTxID, tc.balance, tc.failCode, baseTime)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) {
				t.Fatalf("insert error = %v, want a PostgreSQL error", err)
			}
			if pgErr.Code != "23514" || pgErr.ConstraintName != tc.constraint {
				t.Fatalf("error code %s on %q, want 23514 (check_violation) on %q",
					pgErr.Code, pgErr.ConstraintName, tc.constraint)
			}
		})
	}
}

// M-05: every row the outcome CHECK accepts must be rebuildable by
// scanTransaction, or one such row makes the whole GET page a 500. These rows
// passed the original chk_tx_outcome but break (or are silently changed by)
// the domain's Mark* rules, so migration 00002 rejects them. NOT NULL is not
// "present": the repository stores an absent text as NULL, never as ”.
func TestSchema_M05_OutcomeCheckMatchesTheDomain(t *testing.T) {
	resetTable(t)
	const insert = `
		INSERT INTO transactions (id, account_id, type, amount_cents, currency, status,
			provider_transaction_id, balance_after_cents, failure_code, failure_message,
			provider_executed_at, created_at)
		VALUES ($1, 'acc-1', 'CREDIT', 100, 'MXN', $2, $3, $4, $5, $6, $7, $8)`

	executedAt := ptr(baseTime)
	tests := []struct {
		name       string
		status     string
		provTxID   *string
		balance    *int64
		failCode   *string
		failMsg    *string
		executedAt *time.Time
	}{
		// MarkFailed/MarkUnknown require a message: scanTransaction failed.
		{"FAILED without failure message", "FAILED", nil, nil, ptr("X"), nil, nil},
		{"UNKNOWN without failure message", "UNKNOWN", nil, nil, ptr("X"), nil, nil},
		{"FAILED with empty failure message", "FAILED", nil, nil, ptr("X"), ptr(""), nil},
		{"UNKNOWN with empty failure message", "UNKNOWN", nil, nil, ptr("X"), ptr(""), nil},
		// Mark* require a non-empty code / provider id: scanTransaction failed.
		{"REJECTED with empty failure code", "REJECTED", nil, nil, ptr(""), nil, nil},
		{"FAILED with empty failure code", "FAILED", nil, nil, ptr(""), ptr("m"), nil},
		{"EXECUTED with empty provider transaction id", "EXECUTED", ptr(""), ptr[int64](0), nil, nil, nil},
		// The domain cannot hold these values: scanTransaction dropped them.
		{"EXECUTED with failure message", "EXECUTED", ptr("p"), ptr[int64](0), nil, ptr("m"), nil},
		{"REJECTED with provider executedAt", "REJECTED", nil, nil, ptr("X"), nil, executedAt},
		{"UNKNOWN with provider executedAt", "UNKNOWN", nil, nil, ptr("X"), ptr("m"), executedAt},
		{"REJECTED with empty failure message", "REJECTED", nil, nil, ptr("X"), ptr(""), nil},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := testPool.Exec(context.Background(), insert, uuidN(i+1), tc.status,
				tc.provTxID, tc.balance, tc.failCode, tc.failMsg, tc.executedAt, baseTime)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "chk_tx_outcome" {
				t.Fatalf("insert error = %v, want check_violation (23514) on chk_tx_outcome", err)
			}
		})
	}
}

// M-05, the other direction: the loosest rows the CHECK still accepts are
// exactly the edge cases the domain allows, and List rebuilds them.
func TestSchema_M05_LoosestAcceptedRowsAreRebuilt(t *testing.T) {
	resetTable(t)
	repo := postgres.NewTransactionRepository(testPool)
	const insert = `
		INSERT INTO transactions (id, account_id, type, amount_cents, currency, status,
			provider_transaction_id, balance_after_cents, failure_code, failure_message,
			provider_executed_at, created_at)
		VALUES ($1, 'acc-loose', 'CREDIT', 100, 'MXN', $2, $3, $4, $5, $6, NULL, $7)`
	rows := []struct {
		status   string
		provTxID *string
		balance  *int64
		failCode *string
		failMsg  *string
	}{
		{"EXECUTED", ptr("p"), ptr[int64](0), nil, nil}, // no executedAt
		{"REJECTED", nil, nil, ptr("X"), nil},           // no message
		{"FAILED", nil, nil, ptr("X"), ptr("m")},
		{"UNKNOWN", nil, nil, ptr("X"), ptr("m")},
	}
	for i, r := range rows {
		if _, err := testPool.Exec(context.Background(), insert, uuidN(i+1), r.status,
			r.provTxID, r.balance, r.failCode, r.failMsg, baseTime); err != nil {
			t.Fatalf("insert %s: %v", r.status, err)
		}
	}

	got, err := repo.List(context.Background(), application.ListFilter{AccountID: "acc-loose"}, application.Page{Limit: 10})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != len(rows) {
		t.Fatalf("List returned %d rows, want %d", len(got), len(rows))
	}
}

func TestRepository_FR10_ListFiltersCombined(t *testing.T) {
	resetTable(t)
	repo := postgres.NewTransactionRepository(testPool)
	at := func(minutes int) time.Time { return baseTime.Add(time.Duration(minutes) * time.Minute) }
	save(t, repo,
		txSpec{id: uuidN(1), accountID: "acc-a", txType: domain.TypeCredit, status: domain.StatusExecuted, createdAt: at(1)}.build(t),
		txSpec{id: uuidN(2), accountID: "acc-a", txType: domain.TypeDebit, status: domain.StatusRejected, failureCode: "INSUFFICIENT_FUNDS", createdAt: at(2)}.build(t),
		txSpec{id: uuidN(3), accountID: "acc-a", txType: domain.TypeDebit, status: domain.StatusUnknown, failureCode: "PROVIDER_TIMEOUT", failureMsg: "t", createdAt: at(3)}.build(t),
		txSpec{id: uuidN(4), accountID: "acc-b", txType: domain.TypeDebit, status: domain.StatusUnknown, failureCode: "PROVIDER_TIMEOUT", failureMsg: "t", createdAt: at(4)}.build(t),
		txSpec{id: uuidN(5), accountID: "acc-b", txType: domain.TypeCredit, status: domain.StatusFailed, failureCode: "PROVIDER_UNAVAILABLE", failureMsg: "u", createdAt: at(5)}.build(t),
		txSpec{id: uuidN(6), accountID: "acc-a", txType: domain.TypeCredit, status: domain.StatusUnknown, failureCode: "PROVIDER_TIMEOUT", failureMsg: "t", createdAt: at(6)}.build(t),
	)

	tests := []struct {
		name   string
		filter application.ListFilter
		want   []string
	}{
		{"no filters", application.ListFilter{}, []string{uuidN(6), uuidN(5), uuidN(4), uuidN(3), uuidN(2), uuidN(1)}},
		{"accountId", application.ListFilter{AccountID: "acc-b"}, []string{uuidN(5), uuidN(4)}},
		{"status UNKNOWN", application.ListFilter{Status: domain.StatusUnknown}, []string{uuidN(6), uuidN(4), uuidN(3)}},
		{"type", application.ListFilter{Type: domain.TypeDebit}, []string{uuidN(4), uuidN(3), uuidN(2)}},
		{"accountId and status", application.ListFilter{AccountID: "acc-a", Status: domain.StatusUnknown}, []string{uuidN(6), uuidN(3)}},
		{"accountId, status and type", application.ListFilter{AccountID: "acc-a", Status: domain.StatusUnknown, Type: domain.TypeDebit}, []string{uuidN(3)}},
		{"status and type", application.ListFilter{Status: domain.StatusFailed, Type: domain.TypeCredit}, []string{uuidN(5)}},
		{"no match", application.ListFilter{AccountID: "acc-b", Status: domain.StatusRejected}, []string{}},
		{"unknown account", application.ListFilter{AccountID: "acc-z"}, []string{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := listIDs(t, repo, tc.filter, application.Page{Limit: 100})
			if !slices.Equal(got, tc.want) {
				t.Fatalf("ids = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRepository_FR10_ListOrdersByCreatedAtDescThenIDDesc(t *testing.T) {
	resetTable(t)
	// Both indexes already return rows in created_at DESC, id DESC order, so
	// with an index scan this test would pass even if the query lost its id
	// tiebreaker. Disabling index scans makes the explicit ORDER BY the only
	// source of the order.
	cfg := testPool.Config()
	for _, param := range []string{"enable_indexscan", "enable_indexonlyscan", "enable_bitmapscan"} {
		cfg.ConnConfig.RuntimeParams[param] = "off"
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open pool without index scans: %v", err)
	}
	t.Cleanup(pool.Close)
	repo := postgres.NewTransactionRepository(pool)

	// Ids 2..6 share createdAt and are inserted in ascending id order, the
	// opposite of the expected one, so only id DESC can produce it.
	save(t, repo, txSpec{id: uuidN(1), createdAt: baseTime.Add(time.Microsecond)}.build(t))
	for i := 2; i <= 6; i++ {
		save(t, repo, txSpec{id: uuidN(i), createdAt: baseTime}.build(t))
	}
	save(t, repo, txSpec{id: uuidN(7), createdAt: baseTime.Add(-time.Hour)}.build(t))

	got := listIDs(t, repo, application.ListFilter{}, application.Page{Limit: 100})
	want := []string{uuidN(1), uuidN(6), uuidN(5), uuidN(4), uuidN(3), uuidN(2), uuidN(7)}
	if !slices.Equal(got, want) {
		t.Fatalf("ids = %v, want %v", got, want)
	}
}

// TestRepository_FR10_ListPaginatesWithOffsetAndLimit mirrors S-15: 25 rows
// and limit=10, with the use case asking for limit+1 rows per page.
func TestRepository_FR10_ListPaginatesWithOffsetAndLimit(t *testing.T) {
	resetTable(t)
	repo := postgres.NewTransactionRepository(testPool)
	var all []string // expected order: newest first
	for i := 25; i >= 1; i-- {
		all = append(all, uuidN(i))
	}
	for i := 1; i <= 25; i++ {
		save(t, repo, txSpec{id: uuidN(i), createdAt: baseTime.Add(time.Duration(i) * time.Second)}.build(t))
	}

	const limit = 10
	tests := []struct {
		page     int
		wantRows int
	}{
		{1, limit + 1}, // hasNext
		{2, limit + 1}, // hasNext
		{3, 5},         // last page
		{4, 0},         // past the end
	}
	var seen []string
	for _, tc := range tests {
		got := listIDs(t, repo, application.ListFilter{},
			application.Page{Offset: (tc.page - 1) * limit, Limit: limit + 1})
		if len(got) != tc.wantRows {
			t.Fatalf("page %d: %d rows, want %d", tc.page, len(got), tc.wantRows)
		}
		seen = append(seen, got[:min(len(got), limit)]...)
	}
	// Every row exactly once, in order: no overlaps and no gaps between pages.
	if !slices.Equal(seen, all) {
		t.Fatalf("rows across pages = %v, want %v", seen, all)
	}
}

// TestRepository_H01_ListTimeoutCancelsTheQueryOnTheServer guards the
// cancellation H-01 relies on, with the pool configured as in production:
// when the use case's deadline expires, pgx closes the connection and sends
// PostgreSQL a CancelRequest, so the statement stops on the server and the
// pool slot is free at once, even while the cause of the slowness persists.
func TestRepository_H01_ListTimeoutCancelsTheQueryOnTheServer(t *testing.T) {
	resetTable(t)
	ctx := context.Background()

	// One connection: a slot kept by the cancelled query would block the
	// next Acquire.
	cfg := testPool.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	repo := postgres.NewTransactionRepository(pool)
	save(t, repo, txSpec{id: uuidN(1)}.build(t))

	// An ACCESS EXCLUSIVE lock makes the SELECT wait deterministically,
	// standing in for a query that takes longer than its deadline.
	lock, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = lock.Rollback(ctx) })
	if _, err := lock.Exec(ctx, "LOCK TABLE transactions IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatalf("lock table: %v", err)
	}

	list := application.NewList(repo, 200*time.Millisecond)
	if _, err := list.List(ctx, application.ListQuery{}); !errors.Is(err, application.ErrQueryTimeout) {
		t.Fatalf("List() error = %v, want ErrQueryTimeout", err)
	}

	// With the lock still held, the SELECT must no longer be waiting on it.
	waiting := func() int {
		var n int
		err := testPool.QueryRow(ctx, `
SELECT count(*) FROM pg_stat_activity
WHERE pid <> pg_backend_pid() AND state = 'active'
  AND query LIKE '%ORDER BY created_at DESC, id DESC%'`).Scan(&n)
		if err != nil {
			t.Fatalf("pg_stat_activity: %v", err)
		}
		return n
	}
	pollCtx, stopPolling := context.WithTimeout(ctx, 2*time.Second)
	defer stopPolling()
	for waiting() > 0 {
		if pollCtx.Err() != nil {
			t.Fatal("the cancelled SELECT is still running in PostgreSQL, want it cancelled on the server")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The only slot is free again while the lock is still held.
	acquireCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	conn, err := pool.Acquire(acquireCtx)
	if err != nil {
		t.Fatalf("Acquire() after the timeout: %v, want the slot back in the pool", err)
	}
	conn.Release()

	if err := lock.Rollback(ctx); err != nil {
		t.Fatalf("release lock: %v", err)
	}
	res, err := list.List(ctx, application.ListQuery{})
	if err != nil || len(res.Items) != 1 {
		t.Fatalf("List() after the lock = %d rows, %v; want 1 row, nil", len(res.Items), err)
	}
}
