package domain

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

var testCreatedAt = time.Date(2025, 3, 15, 10, 30, 0, 123456789, time.FixedZone("CST", -6*3600))

func ptr[T any](v T) *T { return &v }

func validParams() NewTransactionParams {
	return NewTransactionParams{
		ID:          "0195f3a2-7c1e-7b52-9d3a-1f2e4c6a8b95",
		AccountID:   "acc-123456",
		Type:        TypeCredit,
		Amount:      ptr(Money(150000)),
		Currency:    "MXN",
		Description: ptr("Transferencia recibida"),
		CreatedAt:   testCreatedAt,
	}
}

func newValidTransaction(t *testing.T) Transaction {
	t.Helper()
	tx, err := NewTransaction(validParams())
	if err != nil {
		t.Fatalf("NewTransaction() error = %v, want nil", err)
	}
	return tx
}

func TestNewTransaction_FR01_BuildsUnresolvedTransaction(t *testing.T) {
	tx := newValidTransaction(t)

	if tx.ID() != "0195f3a2-7c1e-7b52-9d3a-1f2e4c6a8b95" {
		t.Errorf("ID() = %q", tx.ID())
	}
	if tx.AccountID() != "acc-123456" {
		t.Errorf("AccountID() = %q", tx.AccountID())
	}
	if tx.Type() != TypeCredit {
		t.Errorf("Type() = %q, want CREDIT", tx.Type())
	}
	if tx.Amount() != 150000 {
		t.Errorf("Amount() = %d, want 150000", tx.Amount())
	}
	if tx.Currency() != "MXN" {
		t.Errorf("Currency() = %q", tx.Currency())
	}
	if d, ok := tx.Description(); !ok || d != "Transferencia recibida" {
		t.Errorf("Description() = (%q, %v)", d, ok)
	}
	if tx.Status() != "" || tx.IsResolved() {
		t.Errorf("Status() = %q, IsResolved() = %v, want unresolved", tx.Status(), tx.IsResolved())
	}
	assertNoProviderData(t, tx)
	if tx.FailureCode() != "" || tx.FailureMessage() != "" {
		t.Errorf("failure = (%q, %q), want empty", tx.FailureCode(), tx.FailureMessage())
	}
}

func TestNewTransaction_FR09_NormalizesCreatedAtToUTCMicroseconds(t *testing.T) {
	tx := newValidTransaction(t)

	want := time.Date(2025, 3, 15, 16, 30, 0, 123456000, time.UTC)
	if !tx.CreatedAt().Equal(want) || tx.CreatedAt().Location() != time.UTC {
		t.Errorf("CreatedAt() = %v, want %v", tx.CreatedAt(), want)
	}
	if tx.CreatedAt().Nanosecond()%1000 != 0 {
		t.Errorf("CreatedAt() keeps sub-microsecond precision: %v", tx.CreatedAt())
	}
}

func TestNewTransaction_FR01_AcceptsValidFormats(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*NewTransactionParams)
	}{
		{"debit", func(p *NewTransactionParams) { p.Type = TypeDebit }},
		{"description absent", func(p *NewTransactionParams) { p.Description = nil }},
		{"description empty", func(p *NewTransactionParams) { p.Description = ptr("") }},
		{"description 255 runes", func(p *NewTransactionParams) { p.Description = ptr(strings.Repeat("ñ", 255)) }},
		{"accountId 1 rune", func(p *NewTransactionParams) { p.AccountID = "a" }},
		{"accountId 64 multibyte runes", func(p *NewTransactionParams) { p.AccountID = strings.Repeat("é", 64) }},
		{"accountId inner space", func(p *NewTransactionParams) { p.AccountID = "acc 123" }},
		// Zero, negative and non-MXN values are business rules (422), not format.
		{"amount zero", func(p *NewTransactionParams) { p.Amount = ptr(Money(0)) }},
		{"amount negative", func(p *NewTransactionParams) { p.Amount = ptr(Money(-100)) }},
		{"currency lowercase", func(p *NewTransactionParams) { p.Currency = "mxn" }},
		{"currency USD", func(p *NewTransactionParams) { p.Currency = "USD" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := validParams()
			tt.mutate(&p)
			if _, err := NewTransaction(p); err != nil {
				t.Fatalf("NewTransaction() error = %v, want nil", err)
			}
		})
	}
}

func TestNewTransaction_FR01_RejectsInvalidFormat(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*NewTransactionParams)
		field  string
	}{
		{"accountId empty", func(p *NewTransactionParams) { p.AccountID = "" }, "accountId"},
		{"accountId 65 runes", func(p *NewTransactionParams) { p.AccountID = strings.Repeat("é", 65) }, "accountId"},
		{"accountId leading space", func(p *NewTransactionParams) { p.AccountID = " acc-1" }, "accountId"},
		{"accountId trailing space", func(p *NewTransactionParams) { p.AccountID = "acc-1 " }, "accountId"},
		{"accountId trailing tab", func(p *NewTransactionParams) { p.AccountID = "acc-1\t" }, "accountId"},
		{"accountId only spaces", func(p *NewTransactionParams) { p.AccountID = "   " }, "accountId"},
		{"type empty", func(p *NewTransactionParams) { p.Type = "" }, "type"},
		{"type unknown", func(p *NewTransactionParams) { p.Type = "TRANSFER" }, "type"},
		{"type lowercase", func(p *NewTransactionParams) { p.Type = "credit" }, "type"},
		{"amount missing", func(p *NewTransactionParams) { p.Amount = nil }, "amount"},
		{"currency empty", func(p *NewTransactionParams) { p.Currency = "" }, "currency"},
		{"description 256 runes", func(p *NewTransactionParams) { p.Description = ptr(strings.Repeat("ñ", 256)) }, "description"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := validParams()
			tt.mutate(&p)

			tx, err := NewTransaction(p)

			if tx != (Transaction{}) {
				t.Errorf("NewTransaction() returned a non-zero Transaction on error")
			}
			fields := validationFields(t, err)
			if !slices.Equal(fields, []string{tt.field}) {
				t.Errorf("fields = %v, want [%s]", fields, tt.field)
			}
		})
	}
}

func TestNewTransaction_FR01_ReportsAllFormatErrors(t *testing.T) {
	p := NewTransactionParams{
		ID:          "id",
		AccountID:   " ",
		Type:        "TRANSFER",
		Amount:      nil,
		Currency:    "",
		Description: ptr(strings.Repeat("x", 256)),
		CreatedAt:   testCreatedAt,
	}

	_, err := NewTransaction(p)

	fields := validationFields(t, err)
	want := []string{"accountId", "type", "amount", "currency", "description"}
	if !slices.Equal(fields, want) {
		t.Errorf("fields = %v, want %v", fields, want)
	}
}

func TestValidationError_FR01_ClassifiesAsInvalidRequest(t *testing.T) {
	p := validParams()
	p.Type = "TRANSFER"

	_, err := NewTransaction(p)

	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("error %v is not *ValidationError", err)
	}
	if !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("errors.Is(err, ErrInvalidRequest) = false")
	}
	fe := ve.Errors[0]
	if fe.Code != "INVALID_REQUEST" || fe.Field != "type" || fe.Message == "" {
		t.Errorf("FieldError = %+v", fe)
	}
	if !strings.Contains(err.Error(), "type") {
		t.Errorf("Error() = %q, want it to mention the field", err.Error())
	}
}

func TestTransaction_FR08_MarkExecutedStoresProviderData(t *testing.T) {
	tx := newValidTransaction(t)
	executedAt := time.Date(2025, 3, 15, 10, 30, 1, 0, time.UTC)

	got, err := tx.MarkExecuted("txn-789", 550000, executedAt)
	if err != nil {
		t.Fatalf("MarkExecuted() error = %v", err)
	}

	if got.Status() != StatusExecuted || !got.IsResolved() {
		t.Errorf("Status() = %q, want EXECUTED", got.Status())
	}
	if got.ProviderTransactionID() != "txn-789" {
		t.Errorf("ProviderTransactionID() = %q", got.ProviderTransactionID())
	}
	if b, ok := got.BalanceAfter(); !ok || b != 550000 {
		t.Errorf("BalanceAfter() = (%d, %v), want (550000, true)", b, ok)
	}
	if at, ok := got.ProviderExecutedAt(); !ok || !at.Equal(executedAt) {
		t.Errorf("ProviderExecutedAt() = (%v, %v)", at, ok)
	}
	if got.FailureCode() != "" || got.FailureMessage() != "" {
		t.Errorf("failure = (%q, %q), want empty on EXECUTED", got.FailureCode(), got.FailureMessage())
	}
	assertSameRequestData(t, tx, got)
}

func TestTransaction_FR08_MarkExecutedAcceptsNegativeBalanceAndMissingExecutedAt(t *testing.T) {
	got, err := newValidTransaction(t).MarkExecuted("txn-1", -500, time.Time{})
	if err != nil {
		t.Fatalf("MarkExecuted() error = %v", err)
	}
	if b, ok := got.BalanceAfter(); !ok || b != -500 {
		t.Errorf("BalanceAfter() = (%d, %v), want (-500, true)", b, ok)
	}
	if _, ok := got.ProviderExecutedAt(); ok {
		t.Errorf("ProviderExecutedAt() ok = true, want false for zero time")
	}
}

func TestTransaction_FR11_FailureTransitions(t *testing.T) {
	tests := []struct {
		name    string
		mark    func(Transaction) (Transaction, error)
		status  Status
		code    string
		message string
	}{
		{
			name: "rejected with message",
			mark: func(tx Transaction) (Transaction, error) {
				return tx.MarkRejected("INSUFFICIENT_FUNDS", "not enough balance")
			},
			status:  StatusRejected,
			code:    "INSUFFICIENT_FUNDS",
			message: "not enough balance",
		},
		{
			name:   "rejected without message",
			mark:   func(tx Transaction) (Transaction, error) { return tx.MarkRejected("INSUFFICIENT_FUNDS", "") },
			status: StatusRejected,
			code:   "INSUFFICIENT_FUNDS",
		},
		{
			name: "failed",
			mark: func(tx Transaction) (Transaction, error) {
				return tx.MarkFailed("PROVIDER_UNAVAILABLE", "provider unreachable")
			},
			status:  StatusFailed,
			code:    "PROVIDER_UNAVAILABLE",
			message: "provider unreachable",
		},
		{
			name: "unknown",
			mark: func(tx Transaction) (Transaction, error) {
				return tx.MarkUnknown("PROVIDER_TIMEOUT", "provider timed out")
			},
			status:  StatusUnknown,
			code:    "PROVIDER_TIMEOUT",
			message: "provider timed out",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tx := newValidTransaction(t)

			got, err := tt.mark(tx)
			if err != nil {
				t.Fatalf("transition error = %v", err)
			}

			if got.Status() != tt.status || !got.IsResolved() {
				t.Errorf("Status() = %q, want %q", got.Status(), tt.status)
			}
			if got.FailureCode() != tt.code || got.FailureMessage() != tt.message {
				t.Errorf("failure = (%q, %q), want (%q, %q)", got.FailureCode(), got.FailureMessage(), tt.code, tt.message)
			}
			assertNoProviderData(t, got)
			assertSameRequestData(t, tx, got)
		})
	}
}

func TestTransaction_FR11_TransitionsDoNotMutateReceiver(t *testing.T) {
	tx := newValidTransaction(t)
	before := tx

	if _, err := tx.MarkExecuted("txn-789", 550000, time.Time{}); err != nil {
		t.Fatalf("MarkExecuted() error = %v", err)
	}
	if _, err := tx.MarkUnknown("PROVIDER_TIMEOUT", "timeout"); err != nil {
		t.Fatalf("MarkUnknown() error = %v", err)
	}

	if tx != before || tx.IsResolved() {
		t.Errorf("receiver was mutated: %+v", tx)
	}
}

func TestTransaction_FR11_RejectsSecondOutcome(t *testing.T) {
	marks := map[string]func(Transaction) (Transaction, error){
		"executed": func(tx Transaction) (Transaction, error) { return tx.MarkExecuted("txn-1", 100, time.Time{}) },
		"rejected": func(tx Transaction) (Transaction, error) { return tx.MarkRejected("INSUFFICIENT_FUNDS", "") },
		"failed":   func(tx Transaction) (Transaction, error) { return tx.MarkFailed("PROVIDER_UNAVAILABLE", "down") },
		"unknown":  func(tx Transaction) (Transaction, error) { return tx.MarkUnknown("PROVIDER_TIMEOUT", "timeout") },
	}
	for firstName, first := range marks {
		for secondName, second := range marks {
			t.Run(firstName+" then "+secondName, func(t *testing.T) {
				resolved, err := first(newValidTransaction(t))
				if err != nil {
					t.Fatalf("first transition error = %v", err)
				}

				got, err := second(resolved)

				if !errors.Is(err, ErrAlreadyResolved) {
					t.Errorf("error = %v, want ErrAlreadyResolved", err)
				}
				if got != (Transaction{}) {
					t.Errorf("returned a non-zero Transaction on error")
				}
			})
		}
	}
}

func TestTransaction_FR08_RejectsInvalidOutcome(t *testing.T) {
	tests := []struct {
		name string
		mark func(Transaction) (Transaction, error)
	}{
		{"executed without provider id", func(tx Transaction) (Transaction, error) { return tx.MarkExecuted("", 100, time.Time{}) }},
		{"rejected without code", func(tx Transaction) (Transaction, error) { return tx.MarkRejected("", "msg") }},
		{"failed without code", func(tx Transaction) (Transaction, error) { return tx.MarkFailed("", "msg") }},
		{"failed without message", func(tx Transaction) (Transaction, error) { return tx.MarkFailed("PROVIDER_UNAVAILABLE", "") }},
		{"unknown without code", func(tx Transaction) (Transaction, error) { return tx.MarkUnknown("", "msg") }},
		{"unknown without message", func(tx Transaction) (Transaction, error) { return tx.MarkUnknown("PROVIDER_TIMEOUT", "") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tx := newValidTransaction(t)

			got, err := tt.mark(tx)

			if !errors.Is(err, ErrInvalidOutcome) {
				t.Errorf("error = %v, want ErrInvalidOutcome", err)
			}
			if got != (Transaction{}) {
				t.Errorf("returned a non-zero Transaction on error")
			}
			if tx.IsResolved() {
				t.Errorf("receiver became resolved")
			}
		})
	}
}

func TestTransaction_FR11_ZeroValueCannotBeResolved(t *testing.T) {
	var tx Transaction
	if _, err := tx.MarkRejected("INSUFFICIENT_FUNDS", ""); !errors.Is(err, ErrInvalidOutcome) {
		t.Errorf("error = %v, want ErrInvalidOutcome for a Transaction not built by NewTransaction", err)
	}
}

func TestType_FR01_Valid(t *testing.T) {
	for _, tt := range []struct {
		in   Type
		want bool
	}{
		{TypeCredit, true}, {TypeDebit, true}, {"", false}, {"TRANSFER", false}, {"debit", false},
	} {
		if got := tt.in.Valid(); got != tt.want {
			t.Errorf("Type(%q).Valid() = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func validationFields(t *testing.T, err error) []string {
	t.Helper()
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("error = %v, want *ValidationError", err)
	}
	if !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("errors.Is(err, ErrInvalidRequest) = false")
	}
	fields := make([]string, 0, len(ve.Errors))
	for _, fe := range ve.Errors {
		if fe.Code != "INVALID_REQUEST" || fe.Message == "" {
			t.Errorf("FieldError = %+v, want code INVALID_REQUEST and a message", fe)
		}
		fields = append(fields, fe.Field)
	}
	return fields
}

func assertNoProviderData(t *testing.T, tx Transaction) {
	t.Helper()
	if tx.ProviderTransactionID() != "" {
		t.Errorf("ProviderTransactionID() = %q, want empty outside EXECUTED", tx.ProviderTransactionID())
	}
	if b, ok := tx.BalanceAfter(); ok {
		t.Errorf("BalanceAfter() = (%d, true), want absent outside EXECUTED", b)
	}
	if at, ok := tx.ProviderExecutedAt(); ok {
		t.Errorf("ProviderExecutedAt() = (%v, true), want absent outside EXECUTED", at)
	}
}

func assertSameRequestData(t *testing.T, before, after Transaction) {
	t.Helper()
	bd, bok := before.Description()
	ad, aok := after.Description()
	if before.ID() != after.ID() || before.AccountID() != after.AccountID() ||
		before.Type() != after.Type() || before.Amount() != after.Amount() ||
		before.Currency() != after.Currency() || bd != ad || bok != aok ||
		!before.CreatedAt().Equal(after.CreatedAt()) {
		t.Errorf("request data changed across transition")
	}
}

func TestStatus_FR10_Valid(t *testing.T) {
	for _, tt := range []struct {
		in   Status
		want bool
	}{
		{StatusExecuted, true}, {StatusRejected, true}, {StatusFailed, true}, {StatusUnknown, true},
		{"", false}, {"PENDING", false}, {"unknown", false}, {"FOO", false},
	} {
		if got := tt.in.Valid(); got != tt.want {
			t.Errorf("Status(%q).Valid() = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestValidateAccountID_FR10_SameFormatAsPost(t *testing.T) {
	for _, tt := range []struct {
		name string
		in   string
		ok   bool
	}{
		{"valid", "acc-123456", true},
		{"max length in runes", strings.Repeat("ñ", 64), true},
		{"empty", "", false},
		{"too long", strings.Repeat("a", 65), false},
		{"leading space", " acc", false},
		{"trailing space", "acc ", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fe := ValidateAccountID(tt.in)
			if tt.ok {
				if fe != nil {
					t.Fatalf("ValidateAccountID(%q) = %+v, want nil", tt.in, fe)
				}
				return
			}
			if fe == nil {
				t.Fatalf("ValidateAccountID(%q) = nil, want a FieldError", tt.in)
			}
			if fe.Code != CodeInvalidRequest || fe.Field != "accountId" || fe.Message == "" {
				t.Errorf("FieldError = %+v, want INVALID_REQUEST on accountId with a message", fe)
			}
		})
	}
}
