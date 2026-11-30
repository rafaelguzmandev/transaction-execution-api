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
  -- Same outcome invariants as Transaction.Mark*. A CHECK passes on NULL,
  -- hence IS NOT NULL AND <> ''.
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
       AND (CASE WHEN status = 'REJECTED' THEN failure_message IS NULL OR failure_message <> ''
                 ELSE failure_message IS NOT NULL AND failure_message <> '' END))
  )
);

-- Both match ORDER BY created_at DESC, id DESC, with and without accountId.
CREATE INDEX idx_tx_account_created ON transactions (account_id, created_at DESC, id DESC);
CREATE INDEX idx_tx_created         ON transactions (created_at DESC, id DESC);

-- +goose Down
DROP TABLE transactions;
