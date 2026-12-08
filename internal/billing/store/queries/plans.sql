-- CreatePlan enters a pending plan version (maker-checker, OQ-49).
-- name: CreatePlan :one
INSERT INTO billing.plans (id, code, name, country_code, currency, interval, price_minor, prices_include_tax,
  includes, effective_from, effective_to, status, created_by, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 'pending', $12, $13)
RETURNING *;

-- name: GetPlan :one
SELECT * FROM billing.plans WHERE id = $1;

-- name: GetPlanForUpdate :one
SELECT * FROM billing.plans WHERE id = $1 FOR UPDATE;

-- ListPlansInForce: the active versions a client in a country may take
-- at an instant.
-- name: ListPlansInForce :many
SELECT * FROM billing.plans
WHERE country_code = sqlc.arg(country_code) AND status = 'active'
  AND effective_from <= sqlc.arg(at)::timestamptz
  AND (effective_to IS NULL OR effective_to > sqlc.arg(at)::timestamptz)
ORDER BY code, effective_from;

-- name: ListStaffPlans :many
SELECT * FROM billing.plans
WHERE (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (sqlc.narg(country_code)::text IS NULL OR country_code = sqlc.narg(country_code)::text)
ORDER BY created_at DESC, id DESC
LIMIT 200;

-- DecidePlan approves or rejects a pending version.
-- name: DecidePlan :one
UPDATE billing.plans SET status = sqlc.arg(status), decided_by = sqlc.arg(decided_by), decided_at = sqlc.arg(decided_at)
WHERE id = sqlc.arg(id) AND status = 'pending'
RETURNING *;

-- name: EndPlan :one
UPDATE billing.plans SET effective_to = sqlc.arg(effective_to)
WHERE id = sqlc.arg(id) AND status = 'active'
RETURNING *;
