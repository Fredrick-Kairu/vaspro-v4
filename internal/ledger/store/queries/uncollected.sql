-- Uncollected charges (task 11.7, data model §5).

-- name: CreateUncollectedCharge :one
INSERT INTO ledger.uncollected_charges (id, tenant_id, account_id, hold_id, tokens, events, status, created_at)
VALUES ($1, $2, $3, $4, $5, $6, 'open', $7)
RETURNING *;

-- name: GetUncollectedChargeByHold :one
SELECT * FROM ledger.uncollected_charges WHERE hold_id = $1;

-- name: LockUncollectedCharge :one
SELECT * FROM ledger.uncollected_charges WHERE id = $1 FOR UPDATE;

-- name: LockCollectableCharges :many
-- A wallet's charges still to collect, oldest first; the caller holds
-- the balance's lock.
SELECT * FROM ledger.uncollected_charges
WHERE account_id = $1 AND status IN ('open', 'write_off_requested')
ORDER BY created_at, id
FOR UPDATE;

-- name: UpdateUncollectedCharge :exec
UPDATE ledger.uncollected_charges
SET status = @status, collected_at = @collected_at, requested_by = @requested_by, request_reason = @request_reason,
    requested_at = @requested_at, decided_by = @decided_by, decided_at = @decided_at
WHERE id = @id;

-- name: CreateUncollectedChange :exec
INSERT INTO ledger.uncollected_charge_changes (id, tenant_id, charge_id, change, from_status, to_status, actor, reason, at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: ListCollectableWallets :many
-- The wallets with charges to collect across clients, run as
-- ledger_settlement after each window.
SELECT DISTINCT tenant_id, account_id FROM ledger.uncollected_charges
WHERE status IN ('open', 'write_off_requested');

-- name: ListUncollectedPage :many
-- Finance's queue across clients, run as ledger_uncollected_review:
-- oldest first (ids are UUIDv7), filtered, after a cursor.
SELECT * FROM ledger.uncollected_charges
WHERE (sqlc.narg(tenant_id)::uuid IS NULL OR tenant_id = sqlc.narg(tenant_id))
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status))
  AND (sqlc.narg(after)::uuid IS NULL OR id > sqlc.narg(after))
ORDER BY id
LIMIT sqlc.arg(max_rows);

-- name: GetUncollectedTenant :one
-- Which client a charge belongs to, read as ledger_uncollected_review so
-- staff can then act in that client's own transaction.
SELECT tenant_id FROM ledger.uncollected_charges WHERE id = $1;

-- name: ListUncollectedChanges :many
SELECT * FROM ledger.uncollected_charge_changes WHERE charge_id = $1 ORDER BY at, id;
