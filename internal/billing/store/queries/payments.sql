-- RecordInvoicePayment records one payment once per ledger posting; a
-- repeated payment event is pgx.ErrNoRows.
-- name: RecordInvoicePayment :one
INSERT INTO billing.invoice_payments (id, invoice_id, tenant_id, source, amount_minor, payment_intent_id,
  ledger_transaction_id, paid_at, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (ledger_transaction_id) DO NOTHING
RETURNING *;

-- name: ListInvoicePayments :many
SELECT * FROM billing.invoice_payments WHERE invoice_id = $1 ORDER BY paid_at, id;
