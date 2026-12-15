-- Codes (task 11.1; data model §14).

-- name: CreateCode :one
INSERT INTO ussd.codes (id, tenant_id, environment, kind, status, parent, extension_from, extension_to, code,
  network, source, source_ref, app_id, allocated_at)
VALUES (@id, @tenant_id, @environment, @kind, @status, sqlc.narg(parent), sqlc.narg(extension_from),
  sqlc.narg(extension_to), sqlc.narg(code), sqlc.narg(network), @source, sqlc.narg(source_ref), sqlc.narg(app_id), @at)
RETURNING *;

-- name: GetCode :one
SELECT * FROM ussd.codes WHERE id = @id;

-- name: ListCodes :many
SELECT * FROM ussd.codes WHERE environment = @environment AND status <> 'released' ORDER BY allocated_at, id;

-- name: SetCodeApp :one
UPDATE ussd.codes SET app_id = sqlc.narg(app_id) WHERE id = @id AND status <> 'released'
RETURNING *;

-- name: SetCodeStatus :one
-- Suspending, reactivating or releasing; from the status the caller saw,
-- so a concurrent change answers no rows.
UPDATE ussd.codes SET status = @to_status, reason = sqlc.narg(reason),
  released_at = CASE WHEN @to_status::ussd.code_status = 'released' THEN @at::timestamptz END
WHERE id = @id AND status = @from_status
RETURNING *;

-- name: FindSharedCode :one
-- ussd_system: the live allocation holding an extension on a parent, at
-- a session's start.
SELECT * FROM ussd.codes
WHERE environment = @environment AND parent = @parent AND status <> 'released'
  AND @extension::int BETWEEN extension_from AND extension_to;

-- name: FindDedicatedCode :one
-- ussd_system: a dedicated code as dialled on a network.
SELECT * FROM ussd.codes
WHERE environment = @environment AND code = @code AND network = @network AND status <> 'released';

-- name: TakenExtensions :many
-- ussd_system: the extensions held on a parent, for the free list.
SELECT extension_from, extension_to FROM ussd.codes
WHERE environment = @environment AND parent = @parent AND status <> 'released'
ORDER BY extension_from;

-- name: CoolingOff :many
-- ussd_system: channels and ranges released on a parent since a time:
-- kept from anyone but their previous owner (task 11.6).
SELECT id, tenant_id, extension_from, extension_to, released_at FROM ussd.codes
WHERE environment = @environment AND parent = @parent AND status = 'released' AND released_at > @since::timestamptz
ORDER BY extension_from;

-- name: CountSharedCodes :one
-- The account's unreleased channels and ranges in an environment: the
-- sandbox's cap (task 11.6).
SELECT count(*)::int FROM ussd.codes
WHERE environment = @environment AND parent IS NOT NULL AND status <> 'released';

-- name: FindCodeBySource :one
-- ussd_system: the code an application's item registered (task 11.6).
SELECT * FROM ussd.codes WHERE source = @source AND source_ref = @source_ref;

-- name: GetCodeAsSystem :one
-- ussd_system: a code by its ID, for billing's events (task 11.6).
SELECT * FROM ussd.codes WHERE id = @id;

-- name: BlockedCodes :many
-- ussd_system: the codes whose running sessions end at their next step:
-- suspended, or released since a time (task 11.6).
SELECT id FROM ussd.codes
WHERE status = 'suspended' OR (status = 'released' AND released_at > @since::timestamptz);

-- name: FindCoolingOffCode :one
-- ussd_system: a channel or range released on a parent since a time,
-- holding an extension: dialling it shows the pack's released message.
SELECT id FROM ussd.codes
WHERE environment = @environment AND parent = @parent AND status = 'released' AND released_at > @since::timestamptz
  AND @extension::int BETWEEN extension_from AND extension_to
LIMIT 1;

-- name: LockParent :exec
-- Claims on one parent code take turns (task 11.6): concurrent inserts
-- checked by the exclusion constraint can otherwise deadlock; the
-- constraint still decides who wins.
SELECT pg_advisory_xact_lock(hashtextextended('ussd.parent:' || @environment::text || ':' || @parent::text, 0));
