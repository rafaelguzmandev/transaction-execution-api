-- T18: seeds 1,000,000 transactions for the EXPLAIN ANALYZE evidence.
-- DEVELOPMENT ONLY: it TRUNCATEs the table first, so every run starts from
-- the same shape of data. The table must exist (the API applies the
-- migration on start: run `make up` first).
--
-- Distribution (plan §9):
--   status   ≈ 95 % EXECUTED, 4 % REJECTED, 0.5 % FAILED, 0.5 % UNKNOWN
--   type     ≈ 60 % DEBIT, 40 % CREDIT (REJECTED rows are always DEBIT:
--            the mock's only business rejection is INSUFFICIENT_FUNDS)
--   accounts 10,000 (acc-000001 … acc-010000), skewed: low numbers are
--            hotter, like real accounts with very different activity
--   dates    uniform over the 180 days before 2026-11-29 00:00 UTC
-- setseed makes random() reproducible; the UUIDs come from
-- gen_random_uuid() (v4, PostgreSQL 17 has no uuidv7()), which only affects
-- the primary key's insert locality, not the queries under test.

\set ON_ERROR_STOP on

BEGIN;

TRUNCATE transactions;

SELECT setseed(0.18) \gset

INSERT INTO transactions (
  id, account_id, type, amount_cents, currency, description, status,
  provider_transaction_id, balance_after_cents, failure_code, failure_message,
  provider_executed_at, created_at
)
SELECT
  gen_random_uuid(),
  r.account_id,
  s.type,
  CASE s.type
    WHEN 'DEBIT'  THEN 101 + floor(r.r_amount * 999900)::bigint   -- 1.01 … 10,000.00
    ELSE               101 + floor(r.r_amount * 4999900)::bigint  -- 1.01 … 50,000.00
  END,
  'MXN',
  CASE WHEN r.r_desc < 0.3 THEN NULL ELSE 'Seed transaction' END,
  s.status,
  CASE WHEN s.status = 'EXECUTED' THEN 'prv-' || r.g END,
  CASE WHEN s.status = 'EXECUTED' THEN floor(r.r_balance * 10000000)::bigint END,
  CASE s.status
    WHEN 'EXECUTED' THEN NULL
    WHEN 'REJECTED' THEN 'INSUFFICIENT_FUNDS'
    WHEN 'FAILED'   THEN 'PROVIDER_UNAVAILABLE'
    ELSE CASE WHEN r.r_unknown < 0.5 THEN 'PROVIDER_TIMEOUT' ELSE 'PROVIDER_INVALID_RESPONSE' END
  END,
  CASE s.status
    WHEN 'EXECUTED' THEN NULL
    WHEN 'REJECTED' THEN 'Insufficient funds'
    WHEN 'FAILED'   THEN 'Provider unavailable'
    ELSE                 'Provider outcome unknown'
  END,
  CASE WHEN s.status = 'EXECUTED' THEN r.created_at + interval '150 milliseconds' END,
  r.created_at
FROM (
  SELECT
    g,
    -- power(random(), 2) concentrates activity on the lower account numbers.
    'acc-' || lpad((1 + floor(power(random(), 2) * 10000))::int::text, 6, '0') AS account_id,
    random() AS r_status,
    random() AS r_type,
    random() AS r_amount,
    random() AS r_balance,
    random() AS r_desc,
    random() AS r_unknown,
    timestamptz '2026-11-29 00:00:00+00' - random() * interval '180 days' AS created_at
  FROM generate_series(1, 1000000) AS g
) AS r
CROSS JOIN LATERAL (
  SELECT
    CASE
      WHEN r.r_status < 0.950 THEN 'EXECUTED'
      WHEN r.r_status < 0.990 THEN 'REJECTED'
      WHEN r.r_status < 0.995 THEN 'FAILED'
      ELSE                         'UNKNOWN'
    END AS status
) AS st
CROSS JOIN LATERAL (
  SELECT
    st.status,
    CASE WHEN st.status = 'REJECTED' OR r.r_type < 0.6 THEN 'DEBIT' ELSE 'CREDIT' END AS type
) AS s;

COMMIT;

-- Fresh statistics and visibility map, as autovacuum would eventually leave
-- them; without this the first plans would be based on an empty table.
VACUUM (ANALYZE) transactions;

-- Verification: the distribution actually obtained (not the intended one).
\echo '== rows by status'
SELECT status, count(*) AS rows, round(100.0 * count(*) / sum(count(*)) OVER (), 2) AS pct
FROM transactions GROUP BY status ORDER BY rows DESC;

\echo '== rows by type'
SELECT type, count(*) AS rows, round(100.0 * count(*) / sum(count(*)) OVER (), 2) AS pct
FROM transactions GROUP BY type ORDER BY rows DESC;

\echo '== accounts, dates and size'
SELECT count(DISTINCT account_id) AS accounts,
       min(created_at) AS oldest,
       max(created_at) AS newest,
       pg_size_pretty(pg_table_size('transactions')) AS table_size,
       pg_size_pretty(pg_indexes_size('transactions')) AS indexes_size
FROM transactions;

\echo '== rows per account (activity skew)'
SELECT min(n) AS min_rows, percentile_disc(0.5) WITHIN GROUP (ORDER BY n) AS median_rows, max(n) AS max_rows
FROM (SELECT count(*) AS n FROM transactions GROUP BY account_id) AS per_account;
