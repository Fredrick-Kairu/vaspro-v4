-- name: CreateOption :one
INSERT INTO applications.mno_options (id, tenant_id, item_id, round, code, currency, setup_fee_minor,
  recurring_fee_minor, interval, prices_include_tax, held_until, offered_by, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
RETURNING *;

-- name: ListOptions :many
SELECT * FROM applications.mno_options WHERE item_id = $1 ORDER BY round, code;

-- ChooseOption marks one offered option chosen; another chosen one, or
-- one no longer offered, is pgx.ErrNoRows or a unique violation.
-- name: ChooseOption :one
UPDATE applications.mno_options SET status = 'chosen'
WHERE id = sqlc.arg(id) AND item_id = sqlc.arg(item_id) AND status = 'offered'
RETURNING *;

-- SupersedeOptions ends a round when the client asks for more.
-- name: SupersedeOptions :execrows
UPDATE applications.mno_options SET status = 'superseded' WHERE item_id = $1 AND status = 'offered';

-- name: SetChosenOption :one
UPDATE applications.application_items SET chosen_option_id = sqlc.arg(option_id)::uuid, label = sqlc.arg(label)::text
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: LastRound :one
SELECT coalesce(max(round), 0)::smallint AS round FROM applications.mno_options WHERE item_id = $1;

-- ReleaseOptions lets an item's options go back to the operator.
-- name: ReleaseOptions :execrows
UPDATE applications.mno_options SET status = 'released' WHERE item_id = $1 AND status IN ('offered', 'chosen');

-- name: ListOptionsOf :many
SELECT * FROM applications.mno_options WHERE item_id = ANY(sqlc.arg(ids)::uuid[]) ORDER BY item_id, round, code;

-- name: GetOptionForUpdate :one
SELECT * FROM applications.mno_options WHERE id = $1 FOR UPDATE;
