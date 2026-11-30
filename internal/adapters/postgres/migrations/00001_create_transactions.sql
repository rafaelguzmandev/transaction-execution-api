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
  -- Structural invariants of the outcome (business rules such as currency or
  -- limits stay in the code, so changing a policy needs no migration): only
  -- EXECUTED has provider data, and everything else has a failure code.
  CONSTRAINT chk_tx_outcome CHECK (
    (status = 'EXECUTED'
       AND provider_transaction_id IS NOT NULL AND balance_after_cents IS NOT NULL
       AND failure_code IS NULL)
    OR
    (status <> 'EXECUTED'
       AND provider_transaction_id IS NULL AND balance_after_cents IS NULL
       AND failure_code IS NOT NULL)
  )
);

-- Both indexes match ORDER BY created_at DESC, id DESC: the first serves the
-- accountId filter, the second listing without it (with status/type as filter).
CREATE INDEX idx_tx_account_created ON transactions (account_id, created_at DESC, id DESC);
CREATE INDEX idx_tx_created         ON transactions (created_at DESC, id DESC);

-- +goose Down
DROP TABLE transactions;
