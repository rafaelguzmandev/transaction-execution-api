package application

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

// Failure codes stored for FAILED and UNKNOWN transactions (spec §6.1). A
// REJECTED transaction stores the provider's own code instead.
const (
	FailureCodeProviderUnavailable     = "PROVIDER_UNAVAILABLE"
	FailureCodeProviderTimeout         = "PROVIDER_TIMEOUT"
	FailureCodeProviderInvalidResponse = "PROVIDER_INVALID_RESPONSE"
)

// Failure messages are fixed texts: the underlying error may hold internal
// details (addresses, decode errors) that must not reach the client.
const (
	failureMessageUnavailable     = "The provider could not be reached; the transaction was not executed."
	failureMessageTimeout         = "The provider did not respond in time and may have executed the transaction."
	failureMessageInvalidResponse = "The provider returned an invalid response and may have executed the transaction."
)

// SaveDeadline bounds persisting one outcome, INSERT retries and backoffs
// included (ADR-0005). main counts it in the request time budget.
const SaveDeadline = 5 * time.Second

// defaultSaveBackoffs are the waits before each INSERT retry after calling
// the provider (ADR-0005): 2 retries, all inside SaveDeadline. They grow
// because the errors worth retrying (connection refused, a server that is
// restarting) fail in about a millisecond: with a fixed 50 ms the three
// attempts were over in ~100 ms. Growing waits spread them over ~0.5 s, which
// rides out a short blip. A real failover lasts longer than SaveDeadline
// whatever the backoff, and ends in PERSISTENCE_FAILED (spec §6.4).
func defaultSaveBackoffs() []time.Duration {
	return []time.Duration{100 * time.Millisecond, 400 * time.Millisecond}
}

// ExecuteCommand is the input of POST /transactions, already decoded from
// JSON. Amount and Description are pointers to tell "absent" from zero.
type ExecuteCommand struct {
	AccountID   string
	Type        domain.Type
	Amount      *domain.Money
	Currency    string
	Description *string
}

// Execute is the POST /transactions use case (FR-02): validate the format,
// check the business rules, call the provider, persist the outcome, respond.
type Execute struct {
	provider ProviderGateway
	repo     TransactionRepository
	clock    Clock
	ids      IDGenerator
	policy   domain.Policy

	providerDeadline time.Duration
	saveDeadline     time.Duration
	// saveBackoffs holds one wait per INSERT retry: its length is the
	// number of retries.
	saveBackoffs []time.Duration
	// saveWait is the backoff sleep; a test seam.
	saveWait func(ctx context.Context, d time.Duration) bool
}

// NewExecute builds the use case. providerDeadline bounds the whole provider
// call, including the gateway's own safe retries, so it must be at least the
// gateway's worst case (plan §8); it is a safety net, not the per-try timeout.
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

// Execute runs one transaction. The return contract (plan §3) is:
//   - (zero, *domain.ValidationError): format (400) or business rules (422);
//     the provider was not called and nothing was persisted.
//   - (tx, nil): EXECUTED or REJECTED, persisted (201).
//   - (tx, err wrapping a provider sentinel): FAILED or UNKNOWN, persisted
//     (503 / 504 / 502).
//   - (tx, *PersistenceError): the outcome in tx could not be saved (500).
//     It prevails: err matches ErrPersistence and no provider sentinel; the
//     provider error and id travel in its fields for the log (M-03).
func (uc *Execute) Execute(ctx context.Context, cmd ExecuteCommand) (domain.Transaction, error) {
	// The id exists before the provider is called, so every INSERT retry
	// reuses the same primary key (ADR-0005).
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
		// Only reachable through a programming error in resolve.
		return domain.Transaction{}, fmt.Errorf("execute transaction %s: %w", tx.ID(), outcomeErr)
	}

	if err := uc.save(ctx, resolved); err != nil {
		return resolved, persistenceError(resolved, outcomeErr, err)
	}
	return resolved, outcomeErr
}

// persistenceError builds the ErrPersistence of an outcome that could not be
// saved, keeping the provider id and error for the reconciliation log (M-03).
func persistenceError(tx domain.Transaction, outcomeErr, cause error) *PersistenceError {
	providerID := tx.ProviderTransactionID()
	var invalid *InvalidResponseError
	if providerID == "" && errors.As(outcomeErr, &invalid) {
		providerID = invalid.ProviderTransactionID
	}
	return &PersistenceError{
		TransactionID:         tx.ID(),
		ProviderTransactionID: providerID,
		OutcomeErr:            outcomeErr,
		Err:                   cause,
	}
}

// callProvider detaches the call from the client's cancellation: once the
// request may be on its way, a client disconnect must not hide its outcome.
// Values (request id) are kept for logs.
func (uc *Execute) callProvider(ctx context.Context, tx domain.Transaction) (ProviderResult, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), uc.providerDeadline)
	defer cancel()
	return uc.provider.Execute(ctx, NewProviderRequest(tx))
}

// resolve applies the provider answer to tx (spec §6.3). It returns nil for
// EXECUTED and REJECTED, or an error wrapping the provider sentinel the
// handler maps to HTTP for FAILED and UNKNOWN. When in doubt it chooses
// UNKNOWN: it never assumes the money did not move.
func resolve(tx domain.Transaction, res ProviderResult, providerErr error) (domain.Transaction, error) {
	if providerErr == nil {
		resolved, err := applyResult(tx, res)
		if err == nil {
			return resolved, nil
		}
		// The gateway promised a checked answer; a broken one may still
		// mean the provider executed it.
		providerErr = &InvalidResponseError{Err: err}
	} else if res.Outcome != "" {
		// An answer and an error at once is a contradiction.
		providerErr = &InvalidResponseError{
			Err: fmt.Errorf("provider returned %s together with error: %s", res.Outcome, providerErr.Error()),
		}
	}
	return resolveFailure(tx, providerErr)
}

// resolveFailure stores a technical provider error as FAILED or UNKNOWN and
// returns the error the handler maps to HTTP. Uncertain errors are checked
// first, so an error that matches both "never sent" and "maybe executed"
// ends up UNKNOWN.
func resolveFailure(tx domain.Transaction, providerErr error) (domain.Transaction, error) {
	var (
		resolved domain.Transaction
		err      error
	)
	switch {
	case errors.Is(providerErr, ErrProviderTimeout):
		resolved, err = tx.MarkUnknown(FailureCodeProviderTimeout, failureMessageTimeout)
		providerErr = uncertain(ErrProviderTimeout, providerErr)
	case errors.Is(providerErr, ErrProviderInvalidResponse):
		resolved, err = tx.MarkUnknown(FailureCodeProviderInvalidResponse, failureMessageInvalidResponse)
		providerErr = uncertain(ErrProviderInvalidResponse, providerErr)
	case errors.Is(providerErr, ErrProviderUnavailable):
		resolved, err = tx.MarkFailed(FailureCodeProviderUnavailable, failureMessageUnavailable)
	default:
		// An error the gateway did not classify: we cannot tell where it failed.
		resolved, err = tx.MarkUnknown(FailureCodeProviderInvalidResponse, failureMessageInvalidResponse)
		providerErr = &InvalidResponseError{Err: providerErr}
	}
	if err != nil {
		return domain.Transaction{}, err
	}
	return resolved, providerErr
}

// uncertain returns the error of an UNKNOWN outcome. A 503 tells the client
// that retrying is safe, so an UNKNOWN must never carry
// ErrProviderUnavailable, or the handler could answer 503 and invite a
// duplicate movement. When err matches it, only its text is kept, behind
// sentinel: wrapping would keep ErrProviderUnavailable in the chain.
func uncertain(sentinel, err error) error {
	if !errors.Is(err, ErrProviderUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %s", sentinel, err.Error())
}

// applyResult turns a confirmed provider answer into EXECUTED or REJECTED.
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

// save persists tx with one retry per saveBackoffs entry, all with the same
// id and inside one saveDeadline, on a context detached from the client
// (ADR-0005).
// It returns the cause of the last failure; Execute wraps it.
// The repository's Save is idempotent on the id, so a retry after an INSERT
// that did commit is harmless.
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

// wait sleeps for d, or returns false as soon as ctx is done.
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
