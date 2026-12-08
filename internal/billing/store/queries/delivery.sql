-- name: ListDocumentsToDeliver :many
-- As billing_system (task 9.10b): issued invoices (not void) and credit
-- notes not yet delivered, once eTIMS accepted them or isn't needed,
-- oldest first.
SELECT 'invoice'::text AS document_type, i.id, i.tenant_id, i.issued_at
FROM billing.invoices i
WHERE i.delivered_at IS NULL AND i.status IN ('issued', 'partially_paid', 'paid', 'overdue')
  AND i.etims_status IN ('accepted', 'not_required')
UNION ALL
SELECT 'credit_note'::text, n.id, n.tenant_id, n.issued_at
FROM billing.credit_notes n
WHERE n.delivered_at IS NULL AND n.status = 'issued' AND n.etims_status IN ('accepted', 'not_required')
ORDER BY 4, 2
LIMIT $1;

-- name: GetInvoiceForDelivery :one
-- The invoice, locked, unless another sweep is delivering it.
SELECT * FROM billing.invoices WHERE id = $1 FOR UPDATE SKIP LOCKED;

-- name: GetCreditNoteForDelivery :one
SELECT * FROM billing.credit_notes WHERE id = $1 FOR UPDATE SKIP LOCKED;

-- name: DeliverInvoice :one
-- Delivered: due from now, the pack's payment terms on (data model §6).
UPDATE billing.invoices SET delivered_at = sqlc.arg(delivered_at), due_at = sqlc.arg(due_at), pdf_object_key = sqlc.arg(pdf_object_key),
  version = version + 1
WHERE id = sqlc.arg(id) AND delivered_at IS NULL
RETURNING *;

-- name: DeliverCreditNote :one
UPDATE billing.credit_notes SET delivered_at = sqlc.arg(delivered_at), pdf_object_key = sqlc.arg(pdf_object_key), version = version + 1
WHERE id = sqlc.arg(id) AND delivered_at IS NULL
RETURNING *;
