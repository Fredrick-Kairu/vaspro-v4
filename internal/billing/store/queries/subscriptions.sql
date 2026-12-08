-- name: CreateSubscription :one
INSERT INTO billing.subscriptions (id, tenant_id, kind, plan_id, topup_minor, status, started_on, next_bill_on, created_by)
VALUES ($1, $2, $3, $4, $5, 'active', $6, $7, $8)
RETURNING *;

-- name: GetSubscription :one
SELECT * FROM billing.subscriptions WHERE id = $1;

-- name: GetSubscriptionForUpdate :one
SELECT * FROM billing.subscriptions WHERE id = $1 FOR UPDATE;

-- ListSubscriptions: the client's, newest first, with each plan's name
-- and currency.
-- name: ListSubscriptions :many
SELECT s.*, p.name AS plan_name, p.currency AS plan_currency
FROM billing.subscriptions s
LEFT JOIN billing.plans p ON p.id = s.plan_id
ORDER BY s.started_on DESC, s.id DESC;

-- name: SetSubscriptionStatus :one
UPDATE billing.subscriptions
SET status = sqlc.arg(status), cancelled_at = sqlc.narg(cancelled_at), next_bill_on = sqlc.arg(next_bill_on)
WHERE id = sqlc.arg(id)
RETURNING *;
