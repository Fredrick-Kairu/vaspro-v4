-- The payer allowlist (task 8.2c-2, OQ-38).

-- name: LockTenantPayers :exec
-- Serialises a client's allowlist changes, so the cap of 20 holds.
SELECT pg_advisory_xact_lock(hashtextextended('payments.payer_allowlist:' || sqlc.arg(tenant_id)::uuid::text, 0));

-- name: ListPayers :many
SELECT * FROM payments.payer_allowlist WHERE tenant_id = $1 ORDER BY created_at, id;

-- name: CountPayers :one
SELECT count(*) FROM payments.payer_allowlist WHERE tenant_id = $1;

-- name: InsertPayer :one
-- A number already listed is pgx.ErrNoRows: the caller reads it back.
INSERT INTO payments.payer_allowlist (id, tenant_id, phone_e164, created_by, created_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (tenant_id, phone_e164) DO NOTHING
RETURNING *;

-- name: GetPayerByPhone :one
SELECT * FROM payments.payer_allowlist WHERE tenant_id = $1 AND phone_e164 = $2;

-- name: DeletePayer :one
DELETE FROM payments.payer_allowlist WHERE tenant_id = $1 AND id = $2 RETURNING *;

-- name: PayerAllowed :one
SELECT EXISTS (SELECT 1 FROM payments.payer_allowlist WHERE tenant_id = $1 AND phone_e164 = $2);
