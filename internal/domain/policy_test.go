package domain

import (
	"errors"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// policyTx builds a format-valid transaction with the given rule inputs.
func policyTx(t *testing.T, txType Type, amount Money, currency string) Transaction {
	t.Helper()
	p := validParams()
	p.Type, p.Amount, p.Currency = txType, &amount, currency
	tx, err := NewTransaction(p)
	if err != nil {
		t.Fatalf("NewTransaction() error = %v, want nil", err)
	}
	return tx
}

// violationCodes asserts err is a business-rule *ValidationError and returns
// its codes in order. It also checks each FieldError points at the right field.
func violationCodes(t *testing.T, err error) []string {
	t.Helper()
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("Evaluate() error = %v, want *ValidationError", err)
	}
	if !errors.Is(err, ErrBusinessRule) {
		t.Errorf("errors.Is(err, ErrBusinessRule) = false, want true")
	}
	if errors.Is(err, ErrInvalidRequest) {
		t.Errorf("errors.Is(err, ErrInvalidRequest) = true, want false")
	}
	wantField := map[string]string{
		CodeAmountBelowMinimum:  "amount",
		CodeDebitLimitExceeded:  "amount",
		CodeUnsupportedCurrency: "currency",
	}
	codes := make([]string, 0, len(ve.Errors))
	for _, fe := range ve.Errors {
		if fe.Field != wantField[fe.Code] || fe.Message == "" {
			t.Errorf("FieldError = %+v, want field %q and a message", fe, wantField[fe.Code])
		}
		codes = append(codes, fe.Code)
	}
	return codes
}

type policyCase struct {
	name     string
	txType   Type
	amount   Money
	currency string
	want     []string // violation codes in order; nil means allowed
}

func runPolicyCases(t *testing.T, cases []policyCase) {
	t.Helper()
	policy := DefaultPolicy()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := policy.Evaluate(policyTx(t, tc.txType, tc.amount, tc.currency))
			if tc.want == nil {
				if err != nil {
					t.Fatalf("Evaluate() error = %v, want nil", err)
				}
				return
			}
			if got := violationCodes(t, err); !slices.Equal(got, tc.want) {
				t.Errorf("violation codes = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPolicy_FR03_MinimumAmount(t *testing.T) {
	below := []string{CodeAmountBelowMinimum}
	runPolicyCases(t, []policyCase{
		{"1.00 is rejected", TypeCredit, 100, "MXN", below},
		{"1.01 is accepted", TypeCredit, 101, "MXN", nil},
		{"0.99 is rejected", TypeCredit, 99, "MXN", below},
		{"0 is rejected", TypeCredit, 0, "MXN", below},
		{"-0.01 is rejected", TypeCredit, -1, "MXN", below},
		{"-500.00 is rejected", TypeCredit, -50000, "MXN", below},
		{"debit 1.00 is rejected", TypeDebit, 100, "MXN", below},
		{"debit 1.01 is accepted", TypeDebit, 101, "MXN", nil},
		{"debit negative is rejected", TypeDebit, -50000, "MXN", below},
	})
}

func TestPolicy_FR04_S09_DebitLimit(t *testing.T) {
	runPolicyCases(t, []policyCase{
		{"debit 10,000.00 is accepted", TypeDebit, 1_000_000, "MXN", nil},
		{"debit 10,000.01 is rejected", TypeDebit, 1_000_001, "MXN", []string{CodeDebitLimitExceeded}},
		{"credit 10,000.01 is accepted", TypeCredit, 1_000_001, "MXN", nil},
		{"credit 10,000,000.00 is accepted", TypeCredit, 1_000_000_000, "MXN", nil},
	})
}

func TestPolicy_FR05_S10_OnlyMXN(t *testing.T) {
	unsupported := []string{CodeUnsupportedCurrency}
	runPolicyCases(t, []policyCase{
		{"MXN is accepted", TypeCredit, 150000, "MXN", nil},
		{"USD is rejected", TypeCredit, 150000, "USD", unsupported},
		{"EUR is rejected", TypeCredit, 150000, "EUR", unsupported},
		{"lowercase mxn is rejected", TypeCredit, 150000, "mxn", unsupported},
		{"mixed case Mxn is rejected", TypeCredit, 150000, "Mxn", unsupported},
		{"MXN with spaces is rejected", TypeDebit, 150000, " MXN ", unsupported},
	})
}

func TestPolicy_FR06_ReportsAllViolations(t *testing.T) {
	runPolicyCases(t, []policyCase{
		// S-11: 0.50 + USD must produce exactly 2 errors.
		{"0.50 and USD", TypeCredit, 50, "USD", []string{CodeAmountBelowMinimum, CodeUnsupportedCurrency}},
		{"0 and mxn", TypeDebit, 0, "mxn", []string{CodeAmountBelowMinimum, CodeUnsupportedCurrency}},
		{"negative debit and EUR", TypeDebit, -100, "EUR", []string{CodeAmountBelowMinimum, CodeUnsupportedCurrency}},
		{"debit over limit and USD", TypeDebit, 1_000_001, "USD", []string{CodeDebitLimitExceeded, CodeUnsupportedCurrency}},
	})
}

func TestPolicy_FR06_MessagesShowConfiguredLimits(t *testing.T) {
	err := DefaultPolicy().Evaluate(policyTx(t, TypeDebit, 1_000_001, "USD"))
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("Evaluate() error = %v, want *ValidationError", err)
	}
	want := []string{"amount must not exceed 10000.00 for DEBIT", "only MXN is supported"}
	got := make([]string, 0, len(ve.Errors))
	for _, fe := range ve.Errors {
		got = append(got, fe.Message)
	}
	if !slices.Equal(got, want) {
		t.Errorf("messages = %q, want %q", got, want)
	}

	err = DefaultPolicy().Evaluate(policyTx(t, TypeCredit, 100, "MXN"))
	if !errors.As(err, &ve) || ve.Errors[0].Message != "amount must be greater than 1.00" {
		t.Errorf("Evaluate(1.00) error = %v, want message %q", err, "amount must be greater than 1.00")
	}
}

func TestPolicy_FR03_FR04_LimitsAreConfigurable(t *testing.T) {
	policy := Policy{MinAmount: 1000, MaxDebitAmount: 5000, Currency: "USD"}

	if err := policy.Evaluate(policyTx(t, TypeDebit, 5000, "USD")); err != nil {
		t.Fatalf("Evaluate(debit 50.00 USD) error = %v, want nil", err)
	}
	err := policy.Evaluate(policyTx(t, TypeDebit, 5001, "MXN"))
	want := []string{CodeDebitLimitExceeded, CodeUnsupportedCurrency}
	if got := violationCodes(t, err); !slices.Equal(got, want) {
		t.Errorf("violation codes = %v, want %v", got, want)
	}
	err = policy.Evaluate(policyTx(t, TypeCredit, 1000, "USD"))
	if got := violationCodes(t, err); !slices.Equal(got, []string{CodeAmountBelowMinimum}) {
		t.Errorf("violation codes = %v, want [%s]", got, CodeAmountBelowMinimum)
	}
}

// TestDomain_ImportsOnlyStdlib enforces constitution §5: Policy and the rest
// of the domain must not depend on HTTP clients, databases or any adapter.
// A non-stdlib import path has a dot in its first element (github.com/...)
// or starts with the module path.
func TestDomain_ImportsOnlyStdlib(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	forbidden := []string{"net/http", "database/sql"}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			first, _, _ := strings.Cut(path, "/")
			if strings.Contains(first, ".") || strings.Contains(path, "/internal/") || slices.Contains(forbidden, path) {
				t.Errorf("%s imports %q; domain must import only stdlib (no HTTP, SQL or adapters)", name, path)
			}
		}
	}
}
