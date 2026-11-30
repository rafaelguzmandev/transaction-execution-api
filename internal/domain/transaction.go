package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Type is the direction of a money movement.
type Type string

// Supported transaction types.
const (
	TypeCredit Type = "CREDIT"
	TypeDebit  Type = "DEBIT"
)

// Valid reports whether t is exactly CREDIT or DEBIT (case-sensitive).
func (t Type) Valid() bool { return t == TypeCredit || t == TypeDebit }

// Status is the final outcome of a transaction (spec §6.1, ADR-0006). The
// empty Status means "not resolved yet": it only exists in memory between
// building the transaction and applying the provider result, and is never
// persisted, so there is no PENDING value.
type Status string

// Final statuses. EXECUTED and REJECTED are confirmed by the provider; FAILED
// means the request surely never reached it; UNKNOWN means we cannot tell.
const (
	StatusExecuted Status = "EXECUTED"
	StatusRejected Status = "REJECTED"
	StatusFailed   Status = "FAILED"
	StatusUnknown  Status = "UNKNOWN"
)

// Valid reports whether s is one of the four final statuses (case-sensitive).
// The empty "not resolved" Status is not valid.
func (s Status) Valid() bool {
	switch s {
	case StatusExecuted, StatusRejected, StatusFailed, StatusUnknown:
		return true
	}
	return false
}

var (
	// ErrAlreadyResolved means a second outcome was applied to a transaction
	// that already has one. Statuses are final.
	ErrAlreadyResolved = errors.New("transaction already resolved")

	// ErrInvalidOutcome means the outcome data breaks the status invariants
	// (e.g. EXECUTED without a provider transaction id). It is a programming
	// error, never a client one.
	ErrInvalidOutcome = errors.New("invalid transaction outcome")
)

// Format limits from spec §5.1, measured in runes.
const (
	maxAccountIDLength   = 64
	maxDescriptionLength = 255
)

// ValidateAccountID checks the format of an account id (spec §5.1). It is
// shared by POST and by the accountId filter of GET, which must use the same
// format (spec §5.2). It returns nil when id is valid.
func ValidateAccountID(id string) *FieldError {
	var msg string
	switch n := utf8.RuneCountInString(id); {
	case n == 0:
		msg = "accountId is required"
	case !ValidIdentifier(id):
		// Checked before the length: invalid UTF-8 would miscount runes.
		msg = "accountId must be valid UTF-8 without control characters"
	case n > maxAccountIDLength:
		msg = fmt.Sprintf("accountId must be at most %d characters", maxAccountIDLength)
	case strings.TrimSpace(id) != id:
		// Not trimmed silently: the id is sent as-is to the provider (A-09).
		msg = "accountId must not have leading or trailing spaces"
	default:
		return nil
	}
	return &FieldError{Code: CodeInvalidRequest, Field: "accountId", Message: msg}
}

// NewTransactionParams is the input of NewTransaction. Amount and Description
// are pointers to tell "absent" from a zero value: a missing amount is a
// format error, while amount 0 is a business-rule one.
type NewTransactionParams struct {
	ID          string
	AccountID   string
	Type        Type
	Amount      *Money
	Currency    string
	Description *string
	CreatedAt   time.Time
}

// Transaction is an immutable money movement and its outcome. Fields are
// unexported so the only way to change it is a Mark* method, which returns a
// new value. Every text it holds is storable in PostgreSQL (ValidText), so an
// outcome the provider already executed never fails to persist because of
// its text (C-01). Provider data (id, balance, executedAt) exists only in EXECUTED
// and failure data only outside it, mirroring chk_tx_outcome in the database.
type Transaction struct {
	id             string
	accountID      string
	txType         Type
	amount         Money
	currency       string
	description    string
	hasDescription bool
	createdAt      time.Time

	status                Status
	providerTransactionID string
	balanceAfter          Money
	providerExecutedAt    time.Time
	failureCode           string
	failureMessage        string
}

// NewTransaction builds an unresolved transaction after checking the request
// format only (spec §5.1). It reports every format error at once in a
// *ValidationError classified as ErrInvalidRequest. Business rules (minimum,
// debit limit, currency) belong to Policy. createdAt is stored in UTC and
// truncated to microseconds, the precision PostgreSQL keeps, so what is
// returned matches what is persisted.
func NewTransaction(p NewTransactionParams) (Transaction, error) {
	var errs []FieldError
	invalid := func(field, msg string) {
		errs = append(errs, FieldError{Code: CodeInvalidRequest, Field: field, Message: msg})
	}

	if fe := ValidateAccountID(p.AccountID); fe != nil {
		errs = append(errs, *fe)
	}
	if !p.Type.Valid() {
		invalid("type", "type must be CREDIT or DEBIT")
	}
	if p.Amount == nil {
		invalid("amount", "amount is required")
	}
	if p.Currency == "" {
		invalid("currency", "currency is required")
	}
	if p.Description != nil {
		switch {
		case !ValidText(*p.Description):
			invalid("description", "description must be valid UTF-8 without NUL characters")
		case utf8.RuneCountInString(*p.Description) > maxDescriptionLength:
			invalid("description", fmt.Sprintf("description must be at most %d characters", maxDescriptionLength))
		}
	}
	if len(errs) > 0 {
		return Transaction{}, &ValidationError{Kind: ErrInvalidRequest, Errors: errs}
	}

	tx := Transaction{
		id:        p.ID,
		accountID: p.AccountID,
		txType:    p.Type,
		amount:    *p.Amount,
		currency:  p.Currency,
		createdAt: p.CreatedAt.UTC().Truncate(time.Microsecond),
	}
	if p.Description != nil {
		tx.description, tx.hasDescription = *p.Description, true
	}
	return tx, nil
}

// ID returns the transaction id, generated before calling the provider.
func (t Transaction) ID() string { return t.id }

// AccountID returns the account the movement applies to.
func (t Transaction) AccountID() string { return t.accountID }

// Type returns CREDIT or DEBIT.
func (t Transaction) Type() Type { return t.txType }

// Amount returns the requested amount.
func (t Transaction) Amount() Money { return t.amount }

// Currency returns the requested currency, exactly as received.
func (t Transaction) Currency() string { return t.currency }

// Description returns the description and whether the client sent one.
func (t Transaction) Description() (string, bool) { return t.description, t.hasDescription }

// CreatedAt returns when the service received the request (UTC, µs).
func (t Transaction) CreatedAt() time.Time { return t.createdAt }

// Status returns the outcome, or "" if the transaction is not resolved yet.
func (t Transaction) Status() Status { return t.status }

// IsResolved reports whether an outcome has already been applied.
func (t Transaction) IsResolved() bool { return t.status != "" }

// ProviderTransactionID returns the provider's id; empty unless EXECUTED.
func (t Transaction) ProviderTransactionID() string { return t.providerTransactionID }

// BalanceAfter returns the balance reported by the provider; ok only in EXECUTED.
func (t Transaction) BalanceAfter() (Money, bool) {
	return t.balanceAfter, t.status == StatusExecuted
}

// ProviderExecutedAt returns the provider's execution time; ok only in
// EXECUTED and when the provider sent a valid one (spec §6.2).
func (t Transaction) ProviderExecutedAt() (time.Time, bool) {
	return t.providerExecutedAt, !t.providerExecutedAt.IsZero()
}

// FailureCode returns why the transaction was not executed; empty in EXECUTED.
func (t Transaction) FailureCode() string { return t.failureCode }

// FailureMessage returns the human-readable failure detail, if any.
func (t Transaction) FailureMessage() string { return t.failureMessage }

// MarkExecuted applies a provider approval. providerTxID is required; a zero
// executedAt means the provider did not send a valid one.
func (t Transaction) MarkExecuted(providerTxID string, balance Money, executedAt time.Time) (Transaction, error) {
	if err := t.checkResolvable(); err != nil {
		return Transaction{}, err
	}
	if providerTxID == "" {
		return Transaction{}, fmt.Errorf("%w: EXECUTED requires a provider transaction id", ErrInvalidOutcome)
	}
	if !ValidText(providerTxID) {
		return Transaction{}, fmt.Errorf("%w: provider transaction id is not storable text", ErrInvalidOutcome)
	}
	t.status = StatusExecuted
	t.providerTransactionID = providerTxID
	t.balanceAfter = balance
	t.providerExecutedAt = executedAt.UTC()
	return t, nil
}

// MarkRejected applies a rejection confirmed by the provider. code is the
// provider's opaque code; message is optional.
func (t Transaction) MarkRejected(code, message string) (Transaction, error) {
	return t.markFailure(StatusRejected, code, message, false)
}

// MarkFailed records that the request surely never reached the provider.
func (t Transaction) MarkFailed(code, message string) (Transaction, error) {
	return t.markFailure(StatusFailed, code, message, true)
}

// MarkUnknown records that we cannot tell whether the provider executed it.
func (t Transaction) MarkUnknown(code, message string) (Transaction, error) {
	return t.markFailure(StatusUnknown, code, message, true)
}

// markFailure applies any non-EXECUTED outcome. The receiver is a copy, so
// setting its fields never touches the caller's value.
func (t Transaction) markFailure(status Status, code, message string, messageRequired bool) (Transaction, error) {
	if err := t.checkResolvable(); err != nil {
		return Transaction{}, err
	}
	if code == "" {
		return Transaction{}, fmt.Errorf("%w: %s requires a failure code", ErrInvalidOutcome, status)
	}
	if messageRequired && message == "" {
		return Transaction{}, fmt.Errorf("%w: %s requires a failure message", ErrInvalidOutcome, status)
	}
	if !ValidText(code) || !ValidText(message) {
		return Transaction{}, fmt.Errorf("%w: %s failure code or message is not storable text", ErrInvalidOutcome, status)
	}
	t.status = status
	t.failureCode = code
	t.failureMessage = message
	return t, nil
}

// checkResolvable guards every transition: statuses are final, and only a
// transaction built by NewTransaction (it has an id) can get an outcome.
func (t Transaction) checkResolvable() error {
	if t.IsResolved() {
		return fmt.Errorf("%w: status is %s", ErrAlreadyResolved, t.status)
	}
	if t.id == "" {
		return fmt.Errorf("%w: transaction was not built by NewTransaction", ErrInvalidOutcome)
	}
	return nil
}
