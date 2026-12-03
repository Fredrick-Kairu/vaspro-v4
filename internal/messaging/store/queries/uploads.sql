-- Campaign recipient files (task 7.11, data model §8 and §11).

-- name: CreateUpload :one
INSERT INTO messaging.uploads (id, tenant_id, file_name, content_type, object_key, upload_expires_at, delete_after,
  created_by, api_client_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING *;

-- name: GetUpload :one
SELECT * FROM messaging.uploads WHERE id = $1;

-- name: GetUploadForUpdate :one
SELECT * FROM messaging.uploads WHERE id = $1 FOR UPDATE;

-- name: ConfirmUpload :exec
UPDATE messaging.uploads SET status = 'scanning', version = version + 1
WHERE id = sqlc.arg(id) AND status = 'awaiting_upload';

-- name: TakeUpload :exec
-- A campaign takes a ready upload: its file is kept until the campaign
-- has expanded it.
UPDATE messaging.uploads SET delete_after = NULL, version = version + 1 WHERE id = sqlc.arg(id) AND status = 'ready';

-- name: ReleaseUpload :exec
-- Its campaign expanded it, or ended without: the file goes at delete_after.
UPDATE messaging.uploads SET delete_after = sqlc.arg(delete_after)::timestamptz, version = version + 1
WHERE id = sqlc.arg(id) AND delete_after IS NULL;

-- name: ListUploadsToScan :many
-- As messaging_system.
SELECT id, tenant_id FROM messaging.uploads WHERE status = 'scanning' ORDER BY created_at, id LIMIT sqlc.arg(batch_size);

-- name: GetUploadAsSystem :one
SELECT * FROM messaging.uploads WHERE id = $1 FOR UPDATE;

-- name: MarkUploadReady :exec
UPDATE messaging.uploads
SET status = 'ready', size_bytes = sqlc.arg(size_bytes), sha256 = sqlc.arg(sha256), rows_valid = sqlc.arg(rows_valid),
    rows_invalid = sqlc.arg(rows_invalid), finished_at = sqlc.arg(at)::timestamptz,
    delete_after = sqlc.arg(delete_after)::timestamptz, version = version + 1
WHERE id = sqlc.arg(id) AND status = 'scanning';

-- name: FailUpload :exec
UPDATE messaging.uploads
SET status = 'failed', reason_code = sqlc.arg(reason_code), finished_at = sqlc.arg(at)::timestamptz,
    delete_after = sqlc.arg(delete_after)::timestamptz, version = version + 1
WHERE id = sqlc.arg(id) AND status = 'scanning';

-- name: ExpireUploads :execrows
-- As messaging_system: nothing was uploaded through the link in time.
UPDATE messaging.uploads
SET status = 'expired', finished_at = sqlc.arg(now)::timestamptz, version = version + 1
WHERE status = 'awaiting_upload' AND upload_expires_at <= sqlc.arg(now)::timestamptz;

-- name: DueUploadFiles :many
-- As messaging_system: uploads whose files are due to go.
SELECT id, tenant_id, object_key FROM messaging.uploads
WHERE deleted_at IS NULL AND delete_after <= sqlc.arg(now)::timestamptz AND status <> 'scanning'
ORDER BY delete_after, id
LIMIT sqlc.arg(batch_size);

-- name: MarkUploadFilesDeleted :exec
UPDATE messaging.uploads SET deleted_at = sqlc.arg(at)::timestamptz, version = version + 1 WHERE id = sqlc.arg(id);

-- Session advisory locks: one runner per campaign, released with the
-- connection if the runner dies.

-- name: TryLockCampaign :one
SELECT pg_try_advisory_lock(hashtextextended('campaign:' || sqlc.arg(id)::uuid::text, 0));

-- name: UnlockCampaign :one
SELECT pg_advisory_unlock(hashtextextended('campaign:' || sqlc.arg(id)::uuid::text, 0));
