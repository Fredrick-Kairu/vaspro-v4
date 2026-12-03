-- Starter queries (task 7.1): a create and a lookup per table. Tasks 7.2
-- to 7.13 add what their use cases need.

-- name: CreateMessage :one
-- The correlator comes from messaging.sms_correlator_seq. created_at is
-- the app's clock, as its later statuses are (7.12's timeline).
INSERT INTO messaging.messages (id, tenant_id, campaign_id, batch_id, client_ref, recipient, recipient_hash,
  network, sender_id, text, purpose, encoding, segments, tokens, status, reason_code, billable, send_after, final_at, expires_at,
  created_at, updated_at, environment, explorer_user_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20,
  sqlc.arg(created_at), sqlc.arg(created_at), sqlc.arg(environment), sqlc.narg(explorer_user_id))
RETURNING *;

-- name: GetMessage :one
SELECT * FROM messaging.messages WHERE id = $1;

-- name: GetMessageByCorrelator :one
-- As messaging_system, across clients, for delivery reports.
SELECT * FROM messaging.messages WHERE correlator = $1;

-- name: ListMessages :many
-- Newest first (task 7.2), after the cursor's (created_at, id), with the
-- optional filters. RLS keeps it to the tenant.
SELECT * FROM messaging.messages
WHERE (sqlc.narg(status)::messaging.message_status IS NULL OR status = sqlc.narg(status))
  AND (sqlc.narg(campaign_id)::uuid IS NULL OR campaign_id = sqlc.narg(campaign_id))
  AND (sqlc.narg(client_ref)::text IS NULL OR client_ref = sqlc.narg(client_ref))
  AND (sqlc.narg(environment)::text IS NULL OR environment = sqlc.narg(environment))
  AND (sqlc.narg(before_created_at)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(before_created_at), sqlc.narg(before_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_size);

-- name: InsertAutoBuy :exec
-- A send's or a batch's auto-buy (task 8.2b).
INSERT INTO messaging.auto_buys (id, tenant_id, message_id, batch_id, tokens, cost_minor, currency, transaction_id, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: AutoBuyForMessage :one
-- The auto-buy that paid for a message: its own hold's, or its batch's.
SELECT a.* FROM messaging.auto_buys a
WHERE a.message_id = sqlc.arg(message_id)
   OR a.batch_id = (SELECT m.batch_id FROM messaging.messages m WHERE m.id = sqlc.arg(message_id))
LIMIT 1;
