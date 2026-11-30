package domain

import (
	"errors"
	"slices"
	"testing"
	"time"
)

// C-01: PostgreSQL text rejects NUL and invalid UTF-8. A Transaction must
// never hold such text, or the provider could execute it and the INSERT fail.
func TestNewTransaction_FR01_C01_RejectsTextPostgresCannotStore(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*NewTransactionParams)
		field  string
	}{
		{"accountId with NUL", func(p *NewTransactionParams) { p.AccountID = "acc\x00-1" }, "accountId"},
		{"accountId with inner newline", func(p *NewTransactionParams) { p.AccountID = "acc\n1" }, "accountId"},
		{"accountId with inner tab", func(p *NewTransactionParams) { p.AccountID = "acc\t1" }, "accountId"},
		{"accountId with DEL", func(p *NewTransactionParams) { p.AccountID = "acc\x7f1" }, "accountId"},
		{"accountId with C1 control", func(p *NewTransactionParams) { p.AccountID = "acc\u00851" }, "accountId"},
		{"accountId invalid UTF-8", func(p *NewTransactionParams) { p.AccountID = "acc\xff1" }, "accountId"},
		{"description with NUL", func(p *NewTransactionParams) { p.Description = ptr("hola\x00mundo") }, "description"},
		{"description invalid UTF-8", func(p *NewTransactionParams) { p.Description = ptr("hola\xffmundo") }, "description"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := validParams()
			tt.mutate(&p)

			_, err := NewTransaction(p)

			if !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("error = %v, want ErrInvalidRequest", err)
			}
			if fields := validationFields(t, err); !slices.Equal(fields, []string{tt.field}) {
				t.Errorf("fields = %v, want [%s]", fields, tt.field)
			}
		})
	}
}

// Line breaks and tabs are storable and allowed in a free-text description.
func TestNewTransaction_FR01_C01_AcceptsDescriptionWithLineBreaks(t *testing.T) {
	p := validParams()
	p.Description = ptr("línea 1\nlínea 2\r\n\tcon tab 🙂")
	if _, err := NewTransaction(p); err != nil {
		t.Fatalf("NewTransaction() error = %v, want nil", err)
	}
}

// Defense in depth: the gateway already validates the provider answer, but an
// outcome with text PostgreSQL cannot store is still refused by the domain.
func TestTransaction_FR08_C01_RejectsOutcomeTextPostgresCannotStore(t *testing.T) {
	tests := []struct {
		name string
		mark func(Transaction) (Transaction, error)
	}{
		{"executed id with NUL", func(tx Transaction) (Transaction, error) { return tx.MarkExecuted("txn\x00", 100, time.Time{}) }},
		{"executed id invalid UTF-8", func(tx Transaction) (Transaction, error) { return tx.MarkExecuted("txn\xff", 100, time.Time{}) }},
		{"rejected code with NUL", func(tx Transaction) (Transaction, error) { return tx.MarkRejected("CODE\x00", "") }},
		{"rejected message with NUL", func(tx Transaction) (Transaction, error) { return tx.MarkRejected("CODE", "m\x00") }},
		{"rejected message invalid UTF-8", func(tx Transaction) (Transaction, error) { return tx.MarkRejected("CODE", "m\xff") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.mark(newValidTransaction(t))
			if !errors.Is(err, ErrInvalidOutcome) {
				t.Errorf("error = %v, want ErrInvalidOutcome", err)
			}
			if got != (Transaction{}) {
				t.Errorf("returned a non-zero Transaction on error")
			}
		})
	}
}

func TestValidateAccountID_FR10_C01_RejectsControlAndInvalidUTF8(t *testing.T) {
	for _, in := range []string{"acc\x00", "a\nb", "a\x1fb", "a\u0085b", "acc\xff"} {
		if fe := ValidateAccountID(in); fe == nil || fe.Field != "accountId" || fe.Code != CodeInvalidRequest {
			t.Errorf("ValidateAccountID(%q) = %+v, want INVALID_REQUEST on accountId", in, fe)
		}
	}
}
