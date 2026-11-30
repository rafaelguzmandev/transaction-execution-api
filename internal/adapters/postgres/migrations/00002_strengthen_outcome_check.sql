-- M-05: chk_tx_outcome now states exactly the outcome invariants of the
-- domain (Transaction.Mark*), so no row it accepts is rejected by the
-- repository for its outcome. The original accepted rows the domain rejects
-- (FAILED/UNKNOWN without failure_message, '' as a provider id or code),
-- which made a whole GET page fail, and rows whose extra values the domain
-- silently dropped. The request format limits (accountId length and spaces,
-- description length) are not repeated here: only the service writes this
-- table, and it checks them before every INSERT.
--
-- Absent text is NULL, never '': the repository writes '' as NULL. Each
-- "present" test is IS NOT NULL AND <> '' because a CHECK passes when it
-- evaluates to NULL, and NULL <> '' is NULL.
--
-- ADD CONSTRAINT validates every existing row under an ACCESS EXCLUSIVE
-- lock, in the same transaction as the DROP, so the table is never without
-- the check. That is fine at this size; on a large live table it would be
-- ADD ... NOT VALID followed by VALIDATE CONSTRAINT in a separate step.

-- +goose Up
ALTER TABLE transactions DROP CONSTRAINT chk_tx_outcome;
ALTER TABLE transactions ADD CONSTRAINT chk_tx_outcome CHECK (
  (status = 'EXECUTED'
     AND provider_transaction_id IS NOT NULL AND provider_transaction_id <> ''
     AND balance_after_cents IS NOT NULL
     AND failure_code IS NULL AND failure_message IS NULL)
  OR
  (status <> 'EXECUTED'
     AND provider_transaction_id IS NULL AND balance_after_cents IS NULL
     AND provider_executed_at IS NULL
     AND failure_code IS NOT NULL AND failure_code <> ''
     -- REJECTED may come without a message; FAILED and UNKNOWN never do.
     AND (CASE WHEN status = 'REJECTED' THEN failure_message IS NULL OR failure_message <> ''
               ELSE failure_message IS NOT NULL AND failure_message <> '' END))
);

-- +goose Down
ALTER TABLE transactions DROP CONSTRAINT chk_tx_outcome;
ALTER TABLE transactions ADD CONSTRAINT chk_tx_outcome CHECK (
  (status = 'EXECUTED'
     AND provider_transaction_id IS NOT NULL AND balance_after_cents IS NOT NULL
     AND failure_code IS NULL)
  OR
  (status <> 'EXECUTED'
     AND provider_transaction_id IS NULL AND balance_after_cents IS NULL
     AND failure_code IS NOT NULL)
);
