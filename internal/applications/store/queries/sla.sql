-- StartTimer starts a step's timer; one already running is pgx.ErrNoRows.
-- name: StartTimer :one
INSERT INTO applications.sla_timers (id, tenant_id, item_id, phase, started_at, warn_at, breach_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (item_id, phase) WHERE stopped_at IS NULL DO NOTHING
RETURNING *;

-- name: StopTimers :execrows
UPDATE applications.sla_timers SET stopped_at = sqlc.arg(at)::timestamptz
WHERE item_id = sqlc.arg(item_id) AND stopped_at IS NULL;

-- ListDueTimers finds running timers due a warning or a breach, across
-- clients, as applications_system.
-- name: ListDueTimers :many
SELECT * FROM applications.sla_timers
WHERE stopped_at IS NULL AND breached_at IS NULL
  AND ((warned_at IS NULL AND warn_at <= sqlc.arg(now)) OR breach_at <= sqlc.arg(now))
ORDER BY warn_at, id
LIMIT sqlc.arg(max);

-- name: GetTimerForUpdate :one
SELECT * FROM applications.sla_timers WHERE id = $1 FOR UPDATE;

-- name: MarkTimerWarned :one
UPDATE applications.sla_timers SET warned_at = sqlc.arg(at)::timestamptz
WHERE id = sqlc.arg(id) AND warned_at IS NULL AND stopped_at IS NULL
RETURNING *;

-- name: MarkTimerBreached :one
UPDATE applications.sla_timers SET breached_at = sqlc.arg(at)::timestamptz
WHERE id = sqlc.arg(id) AND breached_at IS NULL AND warned_at IS NOT NULL AND stopped_at IS NULL
RETURNING *;

-- name: ListTimersOf :many
SELECT t.* FROM applications.sla_timers t
JOIN applications.application_items i ON i.id = t.item_id
WHERE i.application_id = $1 ORDER BY t.started_at, t.id;
