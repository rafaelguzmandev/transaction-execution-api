package domain

import "fmt"

// Business-rule violation codes (spec §5.1).
const (
	CodeAmountBelowMinimum  = "AMOUNT_BELOW_MINIMUM"
	CodeDebitLimitExceeded  = "DEBIT_LIMIT_EXCEEDED"
	CodeUnsupportedCurrency = "UNSUPPORTED_CURRENCY"
)

// Policy holds the business rules checked before the provider (FR-03..05).
type Policy struct {
	MinAmount      Money  // exclusive
	MaxDebitAmount Money  // inclusive, DEBIT only
	Currency       string // exact match
}

// DefaultPolicy returns the challenge rules: amount > 1.00, DEBIT ≤ 10,000.00, MXN only.
func DefaultPolicy() Policy {
	return Policy{MinAmount: 100, MaxDebitAmount: 1_000_000, Currency: "MXN"}
}

// Evaluate reports every violation at once (FR-06).
func (p Policy) Evaluate(tx Transaction) error {
	var errs []FieldError
	violate := func(code, field, msg string) {
		errs = append(errs, FieldError{Code: code, Field: field, Message: msg})
	}

	if tx.Amount() <= p.MinAmount {
		violate(CodeAmountBelowMinimum, "amount", "amount must be greater than "+p.MinAmount.String())
	}
	if tx.Type() == TypeDebit && tx.Amount() > p.MaxDebitAmount {
		violate(CodeDebitLimitExceeded, "amount",
			fmt.Sprintf("amount must not exceed %s for %s", p.MaxDebitAmount, TypeDebit))
	}
	if tx.Currency() != p.Currency {
		violate(CodeUnsupportedCurrency, "currency", "only "+p.Currency+" is supported")
	}

	if len(errs) > 0 {
		return &ValidationError{Kind: ErrBusinessRule, Errors: errs}
	}
	return nil
}
