-- CreateDraftInvoice starts a client's invoice for one source key (a
-- cycle, a usage month, a one-off). A second run for the same key is
-- pgx.ErrNoRows: the billing run's idempotency (data model §6).
-- name: CreateDraftInvoice :one
INSERT INTO billing.invoices (id, tenant_id, kind, source_key, country_code, currency, period_start, period_end, bill_to)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (tenant_id, source_key) DO NOTHING
RETURNING *;

-- name: GetInvoice :one
SELECT * FROM billing.invoices WHERE id = $1;

-- name: GetInvoiceBySourceKey :one
SELECT * FROM billing.invoices WHERE source_key = $1;

-- name: AddInvoiceLine :one
INSERT INTO billing.invoice_lines (id, invoice_id, tenant_id, line_no, item_type, item_id, description, quantity,
  unit_price_minor, proration, net_minor, tax_code, tax_rate, tax_minor, service_period, revenue_code)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
RETURNING *;

-- name: ListInvoiceLines :many
SELECT * FROM billing.invoice_lines WHERE invoice_id = $1 ORDER BY line_no;

-- NextDocumentNumber takes the next number of a country's series inside
-- the issuing transaction; the row stays locked until it commits, so a
-- rollback leaves no gap (data model §6).
-- name: NextDocumentNumber :one
UPDATE billing.number_series SET next_value = next_value + 1
WHERE country_code = $1 AND doc_type = $2
RETURNING prefix, (next_value - 1)::bigint AS value;

-- IssueInvoice numbers a draft whose totals its lines already set; the
-- issued-invoice trigger fixes it from then on.
-- name: IssueInvoice :one
UPDATE billing.invoices
SET status = 'issued', number = sqlc.arg(number)::text, issued_at = sqlc.arg(issued_at)::timestamptz,
  etims_status = sqlc.arg(etims_status)::text, version = version + 1
WHERE id = sqlc.arg(id) AND status = 'draft'
RETURNING *;

-- name: ListInvoicesToPost :many
-- As billing_system, across clients: issued recurring invoices whose
-- issue posting, or void posting, the ledger hasn't got yet (task 9.6),
-- oldest first. Usage invoices and top-up requests are never posted.
SELECT id, tenant_id FROM billing.invoices
WHERE kind IN ('recurring', 'one_off') AND status <> 'draft' AND total_minor > 0
  AND (ledger_transaction_id IS NULL OR (status = 'void' AND void_transaction_id IS NULL))
ORDER BY issued_at, id
LIMIT $1;

-- name: SetInvoicePosting :execrows
-- The issue posting's ledger transaction, once: a concurrent sweep that
-- got the same (replayed) posting changes nothing.
UPDATE billing.invoices SET ledger_transaction_id = $2
WHERE id = $1 AND ledger_transaction_id IS NULL;

-- name: SetInvoiceVoidPosting :execrows
UPDATE billing.invoices SET void_transaction_id = $2
WHERE id = $1 AND status = 'void' AND ledger_transaction_id IS NOT NULL AND void_transaction_id IS NULL;

-- name: FindInvoiceTenant :one
-- As billing_system: whose invoice it is, for staff.
SELECT tenant_id FROM billing.invoices WHERE id = $1;

-- name: GetInvoiceForUpdate :one
SELECT * FROM billing.invoices WHERE id = $1 FOR UPDATE;

-- name: VoidInvoice :one
UPDATE billing.invoices
SET status = 'void', voided_at = $2, void_reason = $3, voided_by = $4, version = version + 1
WHERE id = $1
RETURNING *;

-- name: SetIssuedUsagePaid :exec
-- A usage invoice is issued paid for what settled from the wallets
-- (task 9.5): partially paid while VAT is left in the receivable.
UPDATE billing.invoices
SET paid_minor = sqlc.arg(paid_minor), status = sqlc.arg(status)::billing.invoice_status,
    paid_at = CASE WHEN sqlc.arg(status)::text = 'paid' THEN sqlc.arg(at)::timestamptz END, version = version + 1
WHERE id = sqlc.arg(id) AND kind = 'usage' AND status = 'issued';

-- name: ListInvoicesToAutoPay :many
-- As billing_system, across clients (tasks 9.7, 9.7b): open invoices
-- auto-pay hasn't tried, of clients with auto-pay on; a rental invoice
-- once its issue posting is in the ledger (a payment credits the
-- receivable the issue debited); a top-up request only by card (never
-- from the wallet it fills).
SELECT i.id, i.tenant_id FROM billing.invoices i
JOIN billing.billing_profiles p ON p.tenant_id = i.tenant_id
WHERE p.auto_pay
  AND i.auto_pay_attempted_at IS NULL
  AND i.status IN ('issued', 'partially_paid', 'overdue')
  AND i.total_minor - i.paid_minor - i.credited_minor > 0
  AND (i.kind = 'usage' OR (i.kind IN ('recurring', 'one_off') AND i.ledger_transaction_id IS NOT NULL)
       OR (i.kind = 'topup_request' AND 'card' = ANY (p.auto_pay_sources)))
ORDER BY i.issued_at, i.id
LIMIT $1;

-- name: MarkAutoPayAttempted :exec
UPDATE billing.invoices SET auto_pay_attempted_at = $2 WHERE id = $1 AND auto_pay_attempted_at IS NULL;

-- name: ApplyInvoicePayment :one
UPDATE billing.invoices
SET paid_minor = sqlc.arg(paid_minor), status = sqlc.arg(status)::billing.invoice_status,
    paid_at = CASE WHEN sqlc.arg(status)::text = 'paid' THEN sqlc.arg(at)::timestamptz END, version = version + 1
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: ListInvoices :many
-- A client's invoices, newest first; drafts are the run's own.
SELECT * FROM billing.invoices
WHERE status <> 'draft'
  AND (sqlc.narg(status)::billing.invoice_status IS NULL OR status = sqlc.narg(status)::billing.invoice_status)
  AND (sqlc.narg(before_issued)::timestamptz IS NULL
       OR (issued_at, id) < (sqlc.narg(before_issued)::timestamptz, sqlc.narg(before_id)::uuid))
ORDER BY issued_at DESC, id DESC
LIMIT sqlc.arg(page_size);

-- SetInvoicePaymentTerms gives a draft its own payment terms (task 10.5).
-- name: SetInvoicePaymentTerms :exec
UPDATE billing.invoices SET payment_terms_days = sqlc.arg(days)::smallint WHERE id = sqlc.arg(id) AND status = 'draft';
