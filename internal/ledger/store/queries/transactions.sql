-- name: CreateTransaction :one
-- A transaction and its entries are inserted in the same database
-- transaction (and savepoint), and must balance per currency by commit
-- (3.2's guards).
INSERT INTO ledger.transactions
  (id, tenant_id, type, idempotency_key, reference_type, reference_id, reverses_id, description, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING *;

-- name: GetTransaction :one
SELECT * FROM ledger.transactions WHERE id = $1;

-- name: GetClientTransactionByKey :one
SELECT * FROM ledger.transactions WHERE tenant_id = $1 AND idempotency_key = $2;

-- name: GetSystemTransactionByKey :one
SELECT * FROM ledger.transactions WHERE tenant_id IS NULL AND idempotency_key = $1;

-- HasLiveTopup is the go-live checklist's "first top-up" (task 8.5): a
-- top-up credited to the tenant's live main wallet that didn't come from
-- the sandbox rail (a staff dev top-up), unless dev top-ups count. In the
-- tenant's transaction: it reads only its own postings' lines.
-- name: HasLiveTopup :one
SELECT EXISTS (
  SELECT 1 FROM ledger.transactions t
  JOIN ledger.entries w ON w.transaction_id = t.id AND w.direction = 'C'
  JOIN ledger.accounts wa ON wa.id = w.account_id AND wa.type = 'main_wallet' AND wa.environment = 'live'
  WHERE t.type = 'topup' AND t.tenant_id = sqlc.arg(tenant_id)::uuid
    AND (sqlc.arg(dev_topups_count)::bool OR NOT EXISTS (
      SELECT 1 FROM ledger.entries c
      JOIN ledger.accounts ca ON ca.id = c.account_id AND ca.type = 'provider_clearing' AND ca.rail = 'sandbox'
      WHERE c.transaction_id = t.id))
) AS has;

-- name: CountReversalsOf :one
-- How many postings reverse a transaction: an invoice is voided once
-- (task 9.6). In the client's transaction, under the receivable's lock.
SELECT count(*) FROM ledger.transactions WHERE reverses_id = $1;
