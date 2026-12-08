-- CreateBillableAsset adds an asset to the register once per source; a
-- repeated billable_asset.activated is pgx.ErrNoRows.
-- name: CreateBillableAsset :one
INSERT INTO billing.billable_assets (id, tenant_id, kind, label, country_code, operator_code, source_type, source_id,
  revenue_code, fee_minor, currency, prices_include_tax, interval, status, billing_starts_on, next_bill_on)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, 'active', $14, $14)
ON CONFLICT (source_type, source_id) DO NOTHING
RETURNING *;

-- name: GetBillableAsset :one
SELECT * FROM billing.billable_assets WHERE id = $1;

-- name: GetAssetBySource :one
SELECT * FROM billing.billable_assets WHERE source_type = $1 AND source_id = $2;

-- name: GetAssetForUpdate :one
SELECT * FROM billing.billable_assets WHERE id = $1 FOR UPDATE;

-- FindAssetTenant finds an asset's account across clients, as
-- billing_system, for staff's release.
-- name: FindAssetTenant :one
SELECT tenant_id FROM billing.billable_assets WHERE id = $1;

-- ReleaseAsset ends an asset's billing at released_on (OQ-50); a
-- suspended or queued asset leaves suspension with it.
-- name: ReleaseAsset :one
UPDATE billing.billable_assets
SET status = 'released', released_on = sqlc.arg(released_on), suspended_at = NULL, suspension_due_at = NULL,
  suspension_invoice_id = NULL, version = version + 1
WHERE id = sqlc.arg(id) AND status <> 'released'
RETURNING *;

-- name: ListAssets :many
SELECT * FROM billing.billable_assets ORDER BY billing_starts_on DESC, id DESC;
