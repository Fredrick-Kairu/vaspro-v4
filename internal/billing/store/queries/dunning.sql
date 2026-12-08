-- ScheduleDunningStep plans one step of an invoice's dunning once.
-- name: ScheduleDunningStep :exec
INSERT INTO billing.dunning_steps (id, invoice_id, tenant_id, step, scheduled_for)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (invoice_id, step) DO NOTHING;

-- name: ListDunningSteps :many
SELECT * FROM billing.dunning_steps WHERE invoice_id = $1 ORDER BY scheduled_for, step;

-- ListInvoicesToSchedule is dunning's first job (task 9.8), as
-- billing_system: open invoices of the kinds chased, with a due date
-- (set at delivery) and no steps yet.
-- name: ListInvoicesToSchedule :many
SELECT i.id, i.tenant_id FROM billing.invoices i
WHERE i.status IN ('issued', 'partially_paid', 'overdue') AND i.due_at IS NOT NULL
  AND i.kind IN ('recurring', 'one_off', 'usage')
  AND NOT EXISTS (SELECT 1 FROM billing.dunning_steps d WHERE d.invoice_id = i.id)
ORDER BY i.due_at, i.id
LIMIT sqlc.arg(max);

-- ListInvoicesWithDueSteps: invoices with a step due by now, as
-- billing_system, oldest step first.
-- name: ListInvoicesWithDueSteps :many
SELECT d.invoice_id, d.tenant_id FROM billing.dunning_steps d
WHERE d.done_at IS NULL AND d.scheduled_for <= sqlc.arg(now)
GROUP BY d.invoice_id, d.tenant_id
ORDER BY min(d.scheduled_for), d.invoice_id
LIMIT sqlc.arg(max);

-- ListUndoneDunningSteps: an invoice's steps not yet done, in order,
-- locked (the invoice is locked first).
-- name: ListUndoneDunningSteps :many
SELECT * FROM billing.dunning_steps WHERE invoice_id = $1 AND done_at IS NULL
ORDER BY scheduled_for, id FOR UPDATE;

-- FinishDunningStep marks a step done once.
-- name: FinishDunningStep :one
UPDATE billing.dunning_steps SET done_at = sqlc.arg(done_at), outcome = sqlc.arg(outcome)
WHERE id = sqlc.arg(id) AND done_at IS NULL
RETURNING *;

-- SetDunningOutcome records a claimed step's outcome after the fact (a
-- reminder whose email failed).
-- name: SetDunningOutcome :exec
UPDATE billing.dunning_steps SET outcome = sqlc.arg(outcome) WHERE id = sqlc.arg(id) AND done_at IS NOT NULL;

-- MarkInvoiceOverdue: an open invoice past its due date.
-- name: MarkInvoiceOverdue :one
UPDATE billing.invoices SET status = 'overdue', version = version + 1
WHERE id = $1 AND status IN ('issued', 'partially_paid')
RETURNING *;

-- ListInvoiceAssetsForUpdate: the unreleased assets an invoice bills.
-- name: ListInvoiceAssetsForUpdate :many
SELECT * FROM billing.billable_assets
WHERE status <> 'released'
  AND id IN (SELECT item_id FROM billing.invoice_lines WHERE invoice_id = $1 AND item_type = 'asset')
ORDER BY id FOR UPDATE;

-- QueueAssetForSuspension puts an active asset in staff's queue.
-- name: QueueAssetForSuspension :one
UPDATE billing.billable_assets
SET suspension_due_at = sqlc.arg(since), suspension_invoice_id = sqlc.arg(invoice_id), version = version + 1
WHERE id = sqlc.arg(id) AND status = 'active' AND suspension_due_at IS NULL
RETURNING *;

-- SuspendAsset suspends an active asset for an invoice, queued or not.
-- name: SuspendAsset :one
UPDATE billing.billable_assets
SET status = 'suspended', suspended_at = sqlc.arg(at), suspension_due_at = NULL,
    suspension_invoice_id = sqlc.arg(invoice_id), version = version + 1
WHERE id = sqlc.arg(id) AND status = 'active'
RETURNING *;

-- ListAssetsHeldBy: the assets an invoice holds, queued or suspended.
-- name: ListAssetsHeldBy :many
SELECT * FROM billing.billable_assets WHERE suspension_invoice_id = $1 ORDER BY id FOR UPDATE;

-- FindOtherHoldingInvoice: another open invoice that bills the asset and
-- has reached its suspension step, which holds it once this one is paid.
-- name: FindOtherHoldingInvoice :one
SELECT i.id FROM billing.invoices i
JOIN billing.dunning_steps d ON d.invoice_id = i.id AND d.step = 'suspend_assets' AND d.outcome IN ('queued_for_staff', 'suspended')
WHERE i.id <> sqlc.arg(exclude) AND i.status IN ('issued', 'partially_paid', 'overdue')
  AND i.total_minor > i.paid_minor + i.credited_minor
  AND EXISTS (SELECT 1 FROM billing.invoice_lines l WHERE l.invoice_id = i.id AND l.item_type = 'asset' AND l.item_id = sqlc.arg(asset_id))
ORDER BY i.due_at, i.id
LIMIT 1;

-- HoldAssetFor moves a held asset to the invoice that now holds it.
-- name: HoldAssetFor :exec
UPDATE billing.billable_assets SET suspension_invoice_id = sqlc.arg(invoice_id), version = version + 1
WHERE id = sqlc.arg(id) AND suspension_invoice_id IS NOT NULL;

-- ReactivateAsset: active again, out of the queue.
-- name: ReactivateAsset :one
UPDATE billing.billable_assets
SET status = 'active', suspended_at = NULL, suspension_due_at = NULL, suspension_invoice_id = NULL, version = version + 1
WHERE id = $1 AND status <> 'released'
RETURNING *;

-- ListSuspensionQueue is staff's due-for-suspension queue, as
-- billing_system: oldest first, with each invoice's number and balance.
-- name: ListSuspensionQueue :many
SELECT a.*, i.number AS invoice_number, i.currency AS invoice_currency,
  (i.total_minor - i.paid_minor - i.credited_minor)::bigint AS invoice_owed_minor
FROM billing.billable_assets a
JOIN billing.invoices i ON i.id = a.suspension_invoice_id
WHERE a.suspension_due_at IS NOT NULL
  AND (a.suspension_due_at, a.id) > (sqlc.arg(after_since)::timestamptz, sqlc.arg(after_id)::uuid)
ORDER BY a.suspension_due_at, a.id
LIMIT sqlc.arg(max);
