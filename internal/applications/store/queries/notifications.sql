-- CreateNotification records a change's notification once; a second for
-- the same change is pgx.ErrNoRows. email_status is 'pending' (with
-- email_next_at) for a change the client is emailed about, else 'none'.
-- name: CreateNotification :one
INSERT INTO applications.notifications (id, tenant_id, state_change_id, email_status, email_next_at, created_at)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (state_change_id) DO NOTHING
RETURNING *;

-- name: GetNotification :one
SELECT * FROM applications.notifications WHERE id = $1;

-- name: MarkNotificationRead :one
UPDATE applications.notifications SET read_at = sqlc.arg(at)::timestamptz
WHERE id = sqlc.arg(id) AND read_at IS NULL
RETURNING *;

-- ListNotifications is a page of the account's notifications with their
-- changes, newest first after the cursor (created_at, id).
-- name: ListNotifications :many
SELECT n.id, n.read_at, n.created_at,
       c.from_state, c.to_state, c.event, c.reason, c.at AS changed_at,
       i.id AS item_id, i.network, i.label,
       a.id AS application_id, a.kind, a.environment,
       t.number AS ticket_number
FROM applications.notifications n
JOIN applications.state_changes c ON c.id = n.state_change_id
JOIN applications.application_items i ON i.id = c.item_id
JOIN applications.applications a ON a.id = i.application_id
LEFT JOIN applications.ops_tickets t ON t.application_id = a.id
WHERE (NOT sqlc.arg(unread_only)::boolean OR n.read_at IS NULL)
  AND (sqlc.narg(environment)::text IS NULL OR a.environment = sqlc.narg(environment)::text)
  AND (sqlc.narg(before_at)::timestamptz IS NULL
       OR (n.created_at, n.id) < (sqlc.narg(before_at)::timestamptz, sqlc.narg(before_id)::uuid))
ORDER BY n.created_at DESC, n.id DESC
LIMIT sqlc.arg(max);

-- ListDueEmails finds notifications whose email is due, across clients,
-- as applications_system.
-- name: ListDueEmails :many
SELECT id, tenant_id FROM applications.notifications
WHERE email_status = 'pending' AND email_next_at <= sqlc.arg(now)::timestamptz
ORDER BY email_next_at, id
LIMIT sqlc.arg(max);

-- LockDueEmail locks a notification whose email is still due; one
-- another sweep holds, or already sent, is pgx.ErrNoRows.
-- name: LockDueEmail :one
SELECT n.id, n.email_attempts, n.created_at,
       c.from_state, c.to_state, c.event, c.reason, c.at AS changed_at,
       i.network, i.label,
       a.id AS application_id, a.kind, a.environment, a.created_by,
       t.number AS ticket_number
FROM applications.notifications n
JOIN applications.state_changes c ON c.id = n.state_change_id
JOIN applications.application_items i ON i.id = c.item_id
JOIN applications.applications a ON a.id = i.application_id
LEFT JOIN applications.ops_tickets t ON t.application_id = a.id
WHERE n.id = sqlc.arg(id) AND n.email_status = 'pending' AND n.email_next_at <= sqlc.arg(now)::timestamptz
FOR UPDATE OF n SKIP LOCKED;

-- name: MarkEmailSent :exec
UPDATE applications.notifications
SET email_status = 'sent', email_attempts = email_attempts + 1, email_next_at = NULL, emailed_at = sqlc.arg(at)::timestamptz
WHERE id = sqlc.arg(id);

-- MarkEmailRetry counts a failed attempt and sets the next.
-- name: MarkEmailRetry :exec
UPDATE applications.notifications
SET email_attempts = email_attempts + 1, email_next_at = sqlc.arg(next_at)::timestamptz
WHERE id = sqlc.arg(id);

-- MarkEmailEnded ends a notification's email without sending it:
-- 'skipped' (nobody to send it to) or 'failed' (given up).
-- name: MarkEmailEnded :exec
UPDATE applications.notifications
SET email_status = sqlc.arg(status)::text, email_attempts = email_attempts + 1, email_next_at = NULL
WHERE id = sqlc.arg(id);
