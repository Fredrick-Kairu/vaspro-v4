-- name: CreateApplication :one
INSERT INTO applications.applications (id, tenant_id, environment, kind, country_code, currency, name, preference,
  purpose, document_ids, created_by, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12)
RETURNING *;

-- name: GetApplication :one
SELECT * FROM applications.applications WHERE id = $1;

-- MarkApplicationSubmitted stamps a draft's submission once.
-- name: MarkApplicationSubmitted :one
UPDATE applications.applications SET submitted_at = sqlc.arg(at)::timestamptz, updated_at = sqlc.arg(at)::timestamptz
WHERE id = sqlc.arg(id) AND submitted_at IS NULL
RETURNING *;

-- name: CreateItem :one
INSERT INTO applications.application_items (id, tenant_id, application_id, network, state_changed_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: ListItems :many
SELECT * FROM applications.application_items WHERE application_id = $1 ORDER BY network;

-- GetItemForUpdate locks an item for a move.
-- name: GetItemForUpdate :one
SELECT * FROM applications.application_items WHERE id = $1 FOR UPDATE;

-- MoveItem changes an item's state; RecordStateChange must be written in
-- the same transaction (the guard checks it at commit). It moves only
-- from the state the caller decided from.
-- name: MoveItem :one
UPDATE applications.application_items SET state = sqlc.arg(to_state), state_changed_at = sqlc.arg(at),
  reason = sqlc.narg(reason),
  activated_at = CASE WHEN sqlc.arg(to_state)::applications.item_state = 'active' THEN coalesce(activated_at, sqlc.arg(at)) ELSE activated_at END
WHERE id = sqlc.arg(id) AND state = sqlc.arg(from_state)
RETURNING *;

-- name: RecordStateChange :one
INSERT INTO applications.state_changes (id, tenant_id, item_id, from_state, to_state, event, actor, actor_id, reason, at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING *;

-- name: ListStateChanges :many
SELECT * FROM applications.state_changes WHERE item_id = $1 ORDER BY at, id;

-- FindItemByInvoice finds the item billing's invoice is for, across
-- clients, as applications_system.
-- name: FindItemByInvoice :one
SELECT * FROM applications.application_items WHERE invoice_id = $1;

-- name: GetApplicationForUpdate :one
SELECT * FROM applications.applications WHERE id = $1 FOR UPDATE;

-- UpdateDraft changes a draft's text and documents; a submitted
-- application is pgx.ErrNoRows.
-- name: UpdateDraft :one
UPDATE applications.applications
SET name = sqlc.narg(name), preference = sqlc.narg(preference), purpose = sqlc.arg(purpose),
  document_ids = sqlc.arg(document_ids)::uuid[], updated_at = sqlc.arg(at)
WHERE id = sqlc.arg(id) AND submitted_at IS NULL
RETURNING *;

-- ListApplications is the account's applications, newest first, after
-- a (created_at, id) cursor; environment and kind are optional filters.
-- name: ListApplications :many
SELECT * FROM applications.applications
WHERE (sqlc.narg(environment)::text IS NULL OR environment = sqlc.narg(environment)::text)
  AND (sqlc.narg(kind)::applications.kind IS NULL OR kind = sqlc.narg(kind)::applications.kind)
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(max);

-- ListItemsOf is the items of several applications, for a page.
-- name: ListItemsOf :many
SELECT * FROM applications.application_items WHERE application_id = ANY(sqlc.arg(ids)::uuid[]) ORDER BY application_id, network;

-- name: SetMNOReference :one
UPDATE applications.application_items SET mno_reference = sqlc.arg(mno_reference)::text WHERE id = sqlc.arg(id)
RETURNING *;

-- name: ListStateChangesOf :many
SELECT c.* FROM applications.state_changes c
JOIN applications.application_items i ON i.id = c.item_id
WHERE i.application_id = $1 ORDER BY c.at, c.id;

-- ListSandboxDue finds sandbox items waiting on staff's or the client's
-- step since before a cutoff, across clients, as applications_system:
-- the sandbox takes those steps itself (data model §13).
-- name: ListSandboxDue :many
SELECT i.* FROM applications.application_items i
JOIN applications.applications a ON a.id = i.application_id
WHERE a.environment = 'sandbox'
  AND i.state IN ('submitted', 'sourcing_options', 'client_choosing', 'applying', 'approved_awaiting_payment')
  AND i.state_changed_at <= sqlc.arg(cutoff)
ORDER BY i.state_changed_at, i.id
LIMIT sqlc.arg(max);

-- SetItemInvoice records the setup fee's invoice once (task 10.5).
-- name: SetItemInvoice :execrows
UPDATE applications.application_items SET invoice_id = sqlc.arg(invoice_id)::uuid
WHERE id = sqlc.arg(id) AND invoice_id IS NULL AND state = 'approved_awaiting_payment';

-- SetPaymentDue starts the window at the invoice's due date (OQ-54).
-- name: SetPaymentDue :execrows
UPDATE applications.application_items SET payment_due_at = sqlc.arg(due_at)::timestamptz
WHERE id = sqlc.arg(id) AND state = 'approved_awaiting_payment';

-- ListAwaitingInvoice is live approved items with no invoice yet, across
-- clients, as applications_system.
-- name: ListAwaitingInvoice :many
SELECT i.* FROM applications.application_items i
JOIN applications.applications a ON a.id = i.application_id
WHERE a.environment = 'live' AND i.state = 'approved_awaiting_payment' AND i.invoice_id IS NULL
ORDER BY i.state_changed_at, i.id
LIMIT sqlc.arg(max);

-- ListWindowsDue is live approved items whose window has ended, across
-- clients, as applications_system.
-- name: ListWindowsDue :many
SELECT i.* FROM applications.application_items i
JOIN applications.applications a ON a.id = i.application_id
WHERE a.environment = 'live' AND i.state = 'approved_awaiting_payment' AND i.payment_due_at <= sqlc.arg(now)::timestamptz
ORDER BY i.payment_due_at, i.id
LIMIT sqlc.arg(max);

-- name: GetOption :one
SELECT * FROM applications.mno_options WHERE id = $1;
