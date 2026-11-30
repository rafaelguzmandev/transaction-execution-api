-- +goose Up
CREATE TABLE transactions (
  id                      UUID        PRIMARY KEY,
  account_id              TEXT        NOT NULL,
  type                    TEXT        NOT NULL CHECK (type IN ('CREDIT','DEBIT')),
  amount_cents            BIGINT      NOT NULL CHECK (amount_cents > 0),
  currency                TEXT        NOT NULL,
  description             TEXT,
  status                  TEXT        NOT NULL CHECK (status IN ('EXECUTED','REJECTED','FAILED','UNKNOWN')),
  provider_transaction_id TEXT,
  balance_after_cents     BIGINT,
  failure_code            TEXT,
  failure_message         TEXT,
  provider_executed_at    TIMESTAMPTZ,
  created_at              TIMESTAMPTZ NOT NULL,
  -- The outcome invariants of the domain (Transaction.Mark*), stated exactly,
  -- so every row the table accepts can be rebuilt by the repository: only
  -- EXECUTED has provider data, and everything else has a failure code.
  -- Business rules (currency, limits) and request format limits stay in the
  -- code, so changing a policy needs no migration.
  --
  -- Absent text is NULL, never '': the repository writes '' as NULL. Each
  -- "present" test is IS NOT NULL AND <> '' because a CHECK passes when it
  -- evaluates to NULL, and NULL <> '' is NULL.
  CONSTRAINT chk_tx_outcome CHECK (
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
  )
);

-- Both indexes match ORDER BY created_at DESC, id DESC: the first serves the
-- accountId filter, the second listing without it (with status/type as filter).
CREATE INDEX idx_tx_account_created ON transactions (account_id, created_at DESC, id DESC);
CREATE INDEX idx_tx_created         ON transactions (created_at DESC, id DESC);

-- +goose Down
DROP TABLE transactions;
