package application

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// Failure codes for FAILED and UNKNOWN transactions (spec §6.1).
const (
	FailureCodeProviderUnavailable     = "PROVIDER_UNAVAILABLE"
	FailureCodeProviderTimeout         = "PROVIDER_TIMEOUT"
	FailureCodeProviderInvalidResponse = "PROVIDER_INVALID_RESPONSE"
)

// Fixed texts: the underlying error may leak internal details.
const (
	failureMessageUnavailable     = "The provider could not be reached; the transaction was not executed."
	failureMessageTimeout         = "The provider did not respond in time and may have executed the transaction."
	failureMessageInvalidResponse = "The provider returned an invalid response and may have executed the transaction."
)

// SaveDeadline bounds persisting one outcome, retries included.
const SaveDeadline = 5 * time.Second

// defaultSaveBackoffs are the waits before each INSERT retry.
func defaultSaveBackoffs() []time.Duration {
	return []time.Duration{100 * time.Millisecond, 400 * time.Millisecond}
}

// ExecuteCommand is the decoded POST /transactions body; pointers mean optional.
type ExecuteCommand struct {
	AccountID   string
	Type        domain.Type
	Amount      *domain.Money
	Currency    string
	Description *string
}

// Execute is the POST /transactions use case (FR-02).
type Execute struct {
	provider ProviderGateway
	repo     TransactionRepository
	clock    Clock
	ids      IDGenerator
	policy   domain.Policy

	providerDeadline time.Duration
	saveDeadline     time.Duration
	saveBackoffs     []time.Duration
	saveWait         func(ctx context.Context, d time.Duration) bool
}

// NewExecute builds the use case. providerDeadline bounds the whole provider
// call and must be at least provider.WorstCase.
func NewExecute(
	provider ProviderGateway,
	repo TransactionRepository,
	clock Clock,
	ids IDGenerator,
	policy domain.Policy,
	providerDeadline time.Duration,
) *Execute {
	return &Execute{
		provider:         provider,
		repo:             repo,
		clock:            clock,
		ids:              ids,
		policy:           policy,
		providerDeadline: providerDeadline,
		saveDeadline:     SaveDeadline,
		saveBackoffs:     defaultSaveBackoffs(),
		saveWait:         wait,
	}
}

// Execute runs one transaction. It returns:
//   - (zero, *domain.ValidationError): 400/422, provider not called.
//   - (tx, nil): EXECUTED or REJECTED (201).
//   - (tx, provider error): FAILED or UNKNOWN (503/504/502).
//   - (tx, *PersistenceError): outcome not saved (500); it prevails.
func (uc *Execute) Execute(ctx context.Context, cmd ExecuteCommand) (domain.Transaction, error) {
	// The id exists before the provider call so INSERT retries reuse it.
	id := uc.ids.NewID()
	createdAt := uc.clock.Now()

	tx, err := domain.NewTransaction(domain.NewTransactionParams{
		ID:          id,
		AccountID:   cmd.AccountID,
		Type:        cmd.Type,
		Amount:      cmd.Amount,
		Currency:    cmd.Currency,
		Description: cmd.Description,
		CreatedAt:   createdAt,
	})
	if err != nil {
		return domain.Transaction{}, err
	}
	if err := uc.policy.Evaluate(tx); err != nil {
		return domain.Transaction{}, err
	}

	result, providerErr := uc.callProvider(ctx, tx)

	resolved, outcomeErr := resolve(tx, result, providerErr)
	if !resolved.IsResolved() {
		return domain.Transaction{}, fmt.Errorf("execute transaction %s: %w", tx.ID(), outcomeErr)
	}

	if err := uc.save(ctx, resolved); err != nil {
		return resolved, &PersistenceError{TransactionID: resolved.ID(), OutcomeErr: outcomeErr, Err: err}
	}
	return resolved, outcomeErr
}

// callProvider ignores client cancellation: a disconnect must not hide the outcome.
func (uc *Execute) callProvider(ctx context.Context, tx domain.Transaction) (ProviderResult, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), uc.providerDeadline)
	defer cancel()
	return uc.provider.Execute(ctx, NewProviderRequest(tx))
}

// resolve applies the provider answer to tx (spec §6.3). When in doubt it
// chooses UNKNOWN.
func resolve(tx domain.Transaction, res ProviderResult, providerErr error) (domain.Transaction, error) {
	if providerErr == nil {
		resolved, err := applyResult(tx, res)
		if err == nil {
			return resolved, nil
		}
		providerErr = fmt.Errorf("%w: %w", ErrProviderInvalidResponse, err)
	} else if res.Outcome != "" {
		providerErr = fmt.Errorf("%w: provider returned %s together with error: %s",
			ErrProviderInvalidResponse, res.Outcome, providerErr.Error())
	}
	return resolveFailure(tx, providerErr)
}

// resolveFailure maps a provider error to FAILED or UNKNOWN. Uncertain
// errors are checked first so an ambiguous error ends up UNKNOWN.
func resolveFailure(tx domain.Transaction, providerErr error) (domain.Transaction, error) {
	var (
		resolved domain.Transaction
		err      error
	)
	switch {
	case errors.Is(providerErr, ErrProviderTimeout):
		resolved, err = tx.MarkUnknown(FailureCodeProviderTimeout, failureMessageTimeout)
	case errors.Is(providerErr, ErrProviderInvalidResponse):
		resolved, err = tx.MarkUnknown(FailureCodeProviderInvalidResponse, failureMessageInvalidResponse)
	case errors.Is(providerErr, ErrProviderUnavailable):
		resolved, err = tx.MarkFailed(FailureCodeProviderUnavailable, failureMessageUnavailable)
	default:
		resolved, err = tx.MarkUnknown(FailureCodeProviderInvalidResponse, failureMessageInvalidResponse)
		providerErr = fmt.Errorf("%w: %w", ErrProviderInvalidResponse, providerErr)
	}
	if err != nil {
		return domain.Transaction{}, err
	}
	return resolved, providerErr
}

func applyResult(tx domain.Transaction, res ProviderResult) (domain.Transaction, error) {
	switch res.Outcome {
	case OutcomeApproved:
		return tx.MarkExecuted(res.TransactionID, res.Balance, res.ExecutedAt)
	case OutcomeRejected:
		return tx.MarkRejected(res.Code, res.Message)
	default:
		return domain.Transaction{}, fmt.Errorf("unknown provider outcome %q", res.Outcome)
	}
}

// save retries the INSERT with the same id; Save is idempotent on it.
func (uc *Execute) save(ctx context.Context, tx domain.Transaction) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), uc.saveDeadline)
	defer cancel()

	err := uc.repo.Save(ctx, tx)
	for _, backoff := range uc.saveBackoffs {
		if err == nil || !uc.saveWait(ctx, backoff) {
			break
		}
		err = uc.repo.Save(ctx, tx)
	}
	return err
}

func wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
