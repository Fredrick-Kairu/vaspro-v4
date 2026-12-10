-- SetCheck records a checklist line: one per ticket and document type,
-- changed by the latest check.
-- name: SetCheck :one
INSERT INTO applications.ticket_checks (id, tenant_id, ticket_id, document_type, verified, note, checked_by, checked_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (ticket_id, document_type) DO UPDATE
SET verified = EXCLUDED.verified, note = EXCLUDED.note, checked_by = EXCLUDED.checked_by, checked_at = EXCLUDED.checked_at
RETURNING *;

-- name: ListChecks :many
SELECT * FROM applications.ticket_checks WHERE ticket_id = $1 ORDER BY document_type;

-- name: CreateBatch :one
INSERT INTO applications.operator_batches (id, network, kind, created_by, created_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- AddBatchItem files a network in a batch; one already filed in another
-- is pgx.ErrNoRows.
-- name: AddBatchItem :one
INSERT INTO applications.operator_batch_items (batch_id, tenant_id, item_id)
VALUES ($1, $2, $3)
ON CONFLICT (item_id) DO NOTHING
RETURNING *;

-- ListBatchCandidates finds live networks of a kind in applying on a
-- network and in no batch, longest waiting first, across clients, as
-- applications_system.
-- name: ListBatchCandidates :many
SELECT i.id, i.tenant_id FROM applications.application_items i
JOIN applications.applications a ON a.id = i.application_id
WHERE i.state = 'applying' AND a.environment = 'live' AND i.network = sqlc.arg(network) AND a.kind = sqlc.arg(kind)
  AND NOT EXISTS (SELECT 1 FROM applications.operator_batch_items b WHERE b.item_id = i.id)
ORDER BY i.state_changed_at, i.id
LIMIT sqlc.arg(max);

-- name: GetBatch :one
SELECT * FROM applications.operator_batches WHERE id = $1;

-- ListBatches is a page of batches, newest first after the cursor, with
-- how many networks each files, as applications_system.
-- name: ListBatches :many
SELECT b.*, (SELECT count(*) FROM applications.operator_batch_items i WHERE i.batch_id = b.id)::int AS items
FROM applications.operator_batches b
WHERE (sqlc.narg(before_at)::timestamptz IS NULL
       OR (b.created_at, b.id) < (sqlc.narg(before_at)::timestamptz, sqlc.narg(before_id)::uuid))
ORDER BY b.created_at DESC, b.id DESC
LIMIT sqlc.arg(max);

-- ListBatchRows is a batch's networks as filed with the operator, as
-- applications_system.
-- name: ListBatchRows :many
SELECT t.number AS ticket_number, i.id AS item_id, i.network, i.label, i.state, i.mno_reference,
       a.id AS application_id, a.tenant_id, a.kind, a.purpose
FROM applications.operator_batch_items b
JOIN applications.application_items i ON i.id = b.item_id
JOIN applications.applications a ON a.id = i.application_id
JOIN applications.ops_tickets t ON t.application_id = a.id
WHERE b.batch_id = $1
ORDER BY t.number, i.network;

-- name: MarkBatchResults :exec
UPDATE applications.operator_batches SET results_applied_at = sqlc.arg(at)::timestamptz WHERE id = sqlc.arg(id);
