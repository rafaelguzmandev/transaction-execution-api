-- T18: EXPLAIN (ANALYZE, BUFFERS) of the queries GET /transactions issues.
-- Each statement is the repository's exact SQL (adapters/postgres List) with
-- the parameters written as literals, which yields the same custom plan pgx
-- gets for an unnamed prepared statement. LIMIT 21 is the default limit (20)
-- plus the extra row that tells whether there is a next page.
-- Run `make seed` first: the plans depend on the seeded data and statistics.

\set ON_ERROR_STOP on
\pset pager off

\echo '== server and indexes'
SELECT version();
SELECT indexname, indexdef FROM pg_indexes WHERE tablename = 'transactions' ORDER BY indexname;
SELECT count(*) AS rows FROM transactions;

\echo ''
\echo '== Q1. accountId (typical account, ~70 rows): GET /transactions?accountId=acc-005000'
EXPLAIN (ANALYZE, BUFFERS)
SELECT id, account_id, type, amount_cents, currency, description, status,
       provider_transaction_id, balance_after_cents, failure_code, failure_message,
       provider_executed_at, created_at
FROM transactions
WHERE account_id = 'acc-005000'
ORDER BY created_at DESC, id DESC
LIMIT 21 OFFSET 0;

\echo ''
\echo '== Q2. accountId (hottest account, ~10k rows): GET /transactions?accountId=acc-000001'
EXPLAIN (ANALYZE, BUFFERS)
SELECT id, account_id, type, amount_cents, currency, description, status,
       provider_transaction_id, balance_after_cents, failure_code, failure_message,
       provider_executed_at, created_at
FROM transactions
WHERE account_id = 'acc-000001'
ORDER BY created_at DESC, id DESC
LIMIT 21 OFFSET 0;

\echo ''
\echo '== Q3. status, frequent: GET /transactions?status=EXECUTED'
EXPLAIN (ANALYZE, BUFFERS)
SELECT id, account_id, type, amount_cents, currency, description, status,
       provider_transaction_id, balance_after_cents, failure_code, failure_message,
       provider_executed_at, created_at
FROM transactions
WHERE status = 'EXECUTED'
ORDER BY created_at DESC, id DESC
LIMIT 21 OFFSET 0;

\echo ''
\echo '== Q4. status, rare (~0.5%): GET /transactions?status=UNKNOWN'
EXPLAIN (ANALYZE, BUFFERS)
SELECT id, account_id, type, amount_cents, currency, description, status,
       provider_transaction_id, balance_after_cents, failure_code, failure_message,
       provider_executed_at, created_at
FROM transactions
WHERE status = 'UNKNOWN'
ORDER BY created_at DESC, id DESC
LIMIT 21 OFFSET 0;

\echo ''
\echo '== Q5. general listing: GET /transactions'
EXPLAIN (ANALYZE, BUFFERS)
SELECT id, account_id, type, amount_cents, currency, description, status,
       provider_transaction_id, balance_after_cents, failure_code, failure_message,
       provider_executed_at, created_at
FROM transactions
ORDER BY created_at DESC, id DESC
LIMIT 21 OFFSET 0;

\echo ''
\echo '== Q6. combined: GET /transactions?accountId=acc-000001&status=EXECUTED&type=DEBIT'
EXPLAIN (ANALYZE, BUFFERS)
SELECT id, account_id, type, amount_cents, currency, description, status,
       provider_transaction_id, balance_after_cents, failure_code, failure_message,
       provider_executed_at, created_at
FROM transactions
WHERE account_id = 'acc-000001' AND status = 'EXECUTED' AND type = 'DEBIT'
ORDER BY created_at DESC, id DESC
LIMIT 21 OFFSET 0;

\echo ''
\echo '== Q7. combined rare, no accountId (~0.2%): GET /transactions?status=UNKNOWN&type=CREDIT'
EXPLAIN (ANALYZE, BUFFERS)
SELECT id, account_id, type, amount_cents, currency, description, status,
       provider_transaction_id, balance_after_cents, failure_code, failure_message,
       provider_executed_at, created_at
FROM transactions
WHERE status = 'UNKNOWN' AND type = 'CREDIT'
ORDER BY created_at DESC, id DESC
LIMIT 21 OFFSET 0;

\echo ''
\echo '== Q8. deep page with a rare status: GET /transactions?status=UNKNOWN&page=200&limit=20'
EXPLAIN (ANALYZE, BUFFERS)
SELECT id, account_id, type, amount_cents, currency, description, status,
       provider_transaction_id, balance_after_cents, failure_code, failure_message,
       provider_executed_at, created_at
FROM transactions
WHERE status = 'UNKNOWN'
ORDER BY created_at DESC, id DESC
LIMIT 21 OFFSET 3980;

\echo ''
\echo '== Q9. deep page, no filter: GET /transactions?page=5000&limit=20'
EXPLAIN (ANALYZE, BUFFERS)
SELECT id, account_id, type, amount_cents, currency, description, status,
       provider_transaction_id, balance_after_cents, failure_code, failure_message,
       provider_executed_at, created_at
FROM transactions
ORDER BY created_at DESC, id DESC
LIMIT 21 OFFSET 99980;
