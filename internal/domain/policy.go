package domain

import "fmt"

// Business-rule violation codes (spec §5.1). They are part of the API
// contract: clients branch on them, so they never change.
const (
	CodeAmountBelowMinimum  = "AMOUNT_BELOW_MINIMUM"
	CodeDebitLimitExceeded  = "DEBIT_LIMIT_EXCEEDED"
	CodeUnsupportedCurrency = "UNSUPPORTED_CURRENCY"
)

// Policy holds the business rules checked before calling the provider
// (FR-03, FR-04, FR-05). The limits are fields, not constants, so they can be
// configured and tested without touching the rules themselves.
type Policy struct {
	// MinAmount is exclusive: an amount must be strictly greater (FR-03).
	MinAmount Money
	// MaxDebitAmount is inclusive and applies only to DEBIT; CREDIT has no
	// business limit (FR-04).
	MaxDebitAmount Money
	// Currency is the only accepted currency, compared exactly: "mxn" is not
	// "MXN" (FR-05).
	Currency string
}

// DefaultPolicy returns the rules of the challenge: amount > 1.00,
// DEBIT ≤ 10,000.00 and MXN only.
func DefaultPolicy() Policy {
	return Policy{MinAmount: 100, MaxDebitAmount: 1_000_000, Currency: "MXN"}
}

// Evaluate checks tx against every rule and reports all violations at once
// (FR-06), so the client can fix them in a single round trip. It returns nil
// or a *ValidationError classified as ErrBusinessRule. It is pure: no I/O, so
// a violation can never reach the provider or the database.
func (p Policy) Evaluate(tx Transaction) error {
	var errs []FieldError
	violate := func(code, field, msg string) {
		errs = append(errs, FieldError{Code: code, Field: field, Message: msg})
	}

	// Zero and negative amounts fall here too: Money allows them, the
	// business does not.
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
