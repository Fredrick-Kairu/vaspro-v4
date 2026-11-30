-- name: SetLimit :one
-- One limit per scope, metric and period; setting it again replaces it.
INSERT INTO messaging.limits (id, tenant_id, scope, scope_ref, metric, period, value, hard, warn_percent, updated_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (tenant_id, scope, scope_ref, metric, period) DO UPDATE
SET value = EXCLUDED.value, hard = EXCLUDED.hard, warn_percent = EXCLUDED.warn_percent,
    updated_by = EXCLUDED.updated_by, updated_at = now()
RETURNING *;

-- name: ListLimits :many
SELECT * FROM messaging.limits ORDER BY scope, scope_ref, metric, period;

-- name: DeleteLimit :execrows
DELETE FROM messaging.limits WHERE id = $1;

-- name: InsertLimitWarning :one
-- Once per limit, level and period: a repeat is pgx.ErrNoRows.
INSERT INTO messaging.limit_warnings (tenant_id, limit_id, period_start, level)
VALUES ($1, $2, $3, $4)
ON CONFLICT DO NOTHING
RETURNING *;
