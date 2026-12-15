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

-- AssetUnpaidInvoices counts the issued invoices with a line for an
-- asset that still owe something (task 11.6): USSD asks before its
-- previous owner reclaims a channel released for non-payment.
-- name: AssetUnpaidInvoices :one
SELECT count(DISTINCT i.id)::int AS unpaid
FROM billing.invoices i
JOIN billing.invoice_lines l ON l.invoice_id = i.id AND l.tenant_id = i.tenant_id
WHERE l.item_type = 'asset' AND l.item_id = sqlc.arg(asset_id)
  AND i.status IN ('issued', 'partially_paid', 'overdue')
  AND i.total_minor - i.paid_minor - i.credited_minor > 0;
