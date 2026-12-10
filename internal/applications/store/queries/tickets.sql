-- OpenTicket opens an application's one ticket; its number comes from
-- the sequence.
-- name: OpenTicket :one
INSERT INTO applications.ops_tickets (id, tenant_id, application_id, opened_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (application_id) DO NOTHING
RETURNING *;

-- name: GetTicketByApplication :one
SELECT * FROM applications.ops_tickets WHERE application_id = $1;

-- name: AssignTicket :one
UPDATE applications.ops_tickets SET assignee_id = $2 WHERE id = $1 RETURNING *;

-- name: AddTicketNote :one
INSERT INTO applications.ticket_notes (id, tenant_id, ticket_id, item_id, author_id, body, visible_to_client, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: ListTicketNotes :many
SELECT * FROM applications.ticket_notes WHERE ticket_id = $1 ORDER BY created_at, id;

-- ListOpenTickets is staff's queue across clients, oldest first, as
-- applications_system.
-- name: ListOpenTickets :many
SELECT * FROM applications.ops_tickets WHERE closed_at IS NULL ORDER BY opened_at, id LIMIT $1;

-- name: ListTicketsOf :many
SELECT * FROM applications.ops_tickets WHERE application_id = ANY(sqlc.arg(ids)::uuid[]);

-- CloseTicket closes an application's ticket once every network is
-- active or ended.
-- name: CloseTicket :execrows
UPDATE applications.ops_tickets SET closed_at = sqlc.arg(at)::timestamptz
WHERE application_id = sqlc.arg(application_id) AND closed_at IS NULL;

-- ListStaffQueue is staff's queue across clients, as applications_system:
-- live applications' open tickets, oldest first, after a (opened_at, id)
-- cursor, optionally one assignee's, one account's, one kind's, or those
-- with a network (and/or a state) of interest. Asking for a ticket by its
-- number finds it closed too (task 10.7b).
-- name: ListStaffQueue :many
SELECT t.* FROM applications.ops_tickets t
JOIN applications.applications a ON a.id = t.application_id
WHERE a.environment = 'live'
  AND (t.closed_at IS NULL OR sqlc.narg(number)::bigint IS NOT NULL)
  AND (sqlc.narg(number)::bigint IS NULL OR t.number = sqlc.narg(number)::bigint)
  AND (sqlc.narg(tenant)::uuid IS NULL OR t.tenant_id = sqlc.narg(tenant)::uuid)
  AND (sqlc.narg(kind)::applications.kind IS NULL OR a.kind = sqlc.narg(kind)::applications.kind)
  AND ((sqlc.narg(network)::text IS NULL AND sqlc.narg(state)::applications.item_state IS NULL)
       OR EXISTS (SELECT 1 FROM applications.application_items i WHERE i.application_id = a.id
                  AND (sqlc.narg(network)::text IS NULL OR i.network = sqlc.narg(network)::text)
                  AND (sqlc.narg(state)::applications.item_state IS NULL OR i.state = sqlc.narg(state)::applications.item_state)))
  AND (sqlc.narg(assignee)::uuid IS NULL OR t.assignee_id = sqlc.narg(assignee)::uuid)
  AND (sqlc.narg(after_opened_at)::timestamptz IS NULL
       OR (t.opened_at, t.id) > (sqlc.narg(after_opened_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY t.opened_at, t.id
LIMIT sqlc.arg(max);

-- name: ListApplicationsByID :many
SELECT * FROM applications.applications WHERE id = ANY(sqlc.arg(ids)::uuid[]);
