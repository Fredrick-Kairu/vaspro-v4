-- Apps and menu versions (task 11.1; data model §14). Every query runs
-- in the client's transaction (RLS) unless it says ussd_system.

-- name: CreateApp :one
INSERT INTO ussd.apps (id, tenant_id, environment, name, mode, url, failover_url, default_message,
  unavailable_message, signing_secret_sealed, created_at, updated_at)
VALUES (@id, @tenant_id, @environment, @name, @mode, sqlc.narg(url), sqlc.narg(failover_url), @default_message,
  sqlc.narg(unavailable_message), sqlc.narg(signing_secret_sealed), @at, @at)
RETURNING *;

-- name: GetApp :one
SELECT * FROM ussd.apps WHERE id = @id;

-- name: ListApps :many
SELECT * FROM ussd.apps WHERE environment = @environment ORDER BY created_at, id;

-- name: SetCurrentVersion :one
-- Publishing or rolling back: the guard checks it's one of the app's
-- published versions.
UPDATE ussd.apps SET current_version_id = @version_id, updated_at = @at WHERE id = @id
RETURNING *;

-- name: CreateVersion :one
INSERT INTO ussd.menu_versions (id, tenant_id, app_id, number, status, nodes, created_at)
VALUES (@id, @tenant_id, @app_id,
  (SELECT coalesce(max(v.number), 0) + 1 FROM ussd.menu_versions v WHERE v.app_id = @app_id),
  'draft', @nodes, @at)
RETURNING *;

-- name: GetVersion :one
SELECT * FROM ussd.menu_versions WHERE id = @id;

-- name: GetDraft :one
SELECT * FROM ussd.menu_versions WHERE app_id = @app_id AND status = 'draft';

-- name: ListVersions :many
SELECT * FROM ussd.menu_versions WHERE app_id = @app_id ORDER BY number DESC;

-- name: UpdateDraft :one
UPDATE ussd.menu_versions SET nodes = @nodes WHERE id = @id AND status = 'draft'
RETURNING *;

-- name: PublishVersion :one
UPDATE ussd.menu_versions SET status = 'published', published_at = @at::timestamptz WHERE id = @id AND status = 'draft'
RETURNING *;

-- name: PreviousPublished :one
-- The published version before the current one: rollback's target.
SELECT v.* FROM ussd.menu_versions v
WHERE v.app_id = @app_id AND v.status = 'published' AND v.number < @before_number
ORDER BY v.number DESC LIMIT 1;

-- name: UpdateApp :one
-- An app's settings (task 11.4); its mode never changes.
UPDATE ussd.apps SET name = @name, url = sqlc.narg(url), failover_url = sqlc.narg(failover_url),
  default_message = @default_message, unavailable_message = sqlc.narg(unavailable_message), updated_at = @at
WHERE id = @id
RETURNING *;

-- name: SetAppSecret :one
-- A menu or callback app's new signing secret, sealed (task 11.4).
UPDATE ussd.apps SET signing_secret_sealed = @signing_secret_sealed, updated_at = @at WHERE id = @id
RETURNING *;

-- name: GetVersionByNumber :one
SELECT * FROM ussd.menu_versions WHERE app_id = @app_id AND number = @number;
