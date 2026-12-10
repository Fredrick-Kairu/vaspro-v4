-- name: CreateCreditNote :one
INSERT INTO billing.credit_notes (id, tenant_id, invoice_id, reason, net_minor, tax_minor, receivable_minor,
  wallet_credit_minor, status, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'pending_approval', $9)
RETURNING *;

-- name: GetCreditNote :one
SELECT * FROM billing.credit_notes WHERE id = $1;

-- name: GetCreditNoteForUpdate :one
SELECT * FROM billing.credit_notes WHERE id = $1 FOR UPDATE;

-- name: FindCreditNoteTenant :one
-- As billing_system: whose credit note it is (staff act in its client's transaction).
SELECT tenant_id FROM billing.credit_notes WHERE id = $1;

-- name: InsertCreditNoteLine :exec
INSERT INTO billing.credit_note_lines (id, credit_note_id, tenant_id, invoice_line_id, net_minor, tax_minor)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: ListCreditNoteLines :many
-- A credit note's lines with what the ledger and eTIMS need of each.
SELECT c.*, l.revenue_code, l.tax_code, l.tax_rate, l.description, l.line_no FROM billing.credit_note_lines c
JOIN billing.invoice_lines l ON l.id = c.invoice_line_id
WHERE c.credit_note_id = $1
ORDER BY l.line_no;

-- name: CreditedByLine :many
-- What credit notes already take from each of an invoice's lines: issued
-- ones, and pending ones too when raising (task 9.9).
SELECT c.invoice_line_id, sum(c.net_minor)::bigint AS net_minor, sum(c.tax_minor)::bigint AS tax_minor
FROM billing.credit_note_lines c
JOIN billing.credit_notes n ON n.id = c.credit_note_id
WHERE n.invoice_id = sqlc.arg(invoice_id)
  AND (n.status = 'issued' OR (sqlc.arg(with_pending)::boolean AND n.status = 'pending_approval'))
  AND n.id <> sqlc.arg(exclude)
GROUP BY c.invoice_line_id;

-- name: IssueCreditNote :one
UPDATE billing.credit_notes
SET status = 'issued', number = sqlc.arg(number), approved_by = sqlc.arg(approved_by), decided_at = sqlc.arg(at),
    issued_at = sqlc.arg(at), etims_status = sqlc.arg(etims_status), receivable_minor = sqlc.arg(receivable_minor),
    wallet_credit_minor = sqlc.arg(wallet_credit_minor), version = version + 1
WHERE id = sqlc.arg(id) AND status = 'pending_approval'
RETURNING *;

-- name: RejectCreditNote :one
UPDATE billing.credit_notes
SET status = 'rejected', rejected_by = sqlc.arg(rejected_by), rejection_reason = sqlc.arg(reason), decided_at = sqlc.arg(at),
    version = version + 1
WHERE id = sqlc.arg(id) AND status = 'pending_approval'
RETURNING *;

-- name: ApplyCreditToInvoice :one
UPDATE billing.invoices
SET paid_minor = sqlc.arg(paid_minor), credited_minor = sqlc.arg(credited_minor), status = sqlc.arg(status)::billing.invoice_status,
    paid_at = CASE WHEN sqlc.arg(status)::text = 'paid' THEN coalesce(paid_at, sqlc.arg(at)::timestamptz) END, version = version + 1
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: ListStaffCreditNotes :many
-- Staff's credit notes across clients, as billing_system, oldest first,
-- by status; each with its invoice's number.
SELECT sqlc.embed(n), i.number AS invoice_number FROM billing.credit_notes n
JOIN billing.invoices i ON i.id = n.invoice_id
WHERE n.status = sqlc.arg(status)
  AND (n.created_at, n.id) > (sqlc.arg(after_created)::timestamptz, sqlc.arg(after_id)::uuid)
ORDER BY n.created_at, n.id
LIMIT sqlc.arg(max);

-- name: ListInvoiceCreditNotes :many
-- An invoice's issued credit notes, oldest first.
SELECT * FROM billing.credit_notes WHERE invoice_id = $1 AND status = 'issued' ORDER BY issued_at, id;

-- name: ListTenantCreditNotes :many
-- A client's issued credit notes, newest first, with each invoice's number.
SELECT sqlc.embed(n), i.number AS invoice_number FROM billing.credit_notes n
JOIN billing.invoices i ON i.id = n.invoice_id
WHERE n.status = 'issued'
  AND (sqlc.arg(first_page)::boolean OR (n.issued_at, n.id) < (sqlc.arg(after_issued)::timestamptz, sqlc.arg(after_id)::uuid))
ORDER BY n.issued_at DESC, n.id DESC
LIMIT sqlc.arg(max);

-- name: ListCreditNotesToPost :many
-- As billing_system: issued credit notes the ledger hasn't got, once
-- their rental invoice's issue posting is in (task 9.9).
SELECT n.id, n.tenant_id FROM billing.credit_notes n
JOIN billing.invoices i ON i.id = n.invoice_id
WHERE n.status = 'issued' AND n.ledger_transaction_id IS NULL
  AND (i.kind NOT IN ('recurring', 'one_off') OR i.ledger_transaction_id IS NOT NULL)
ORDER BY n.issued_at, n.id
LIMIT sqlc.arg(max);

-- name: SetCreditNotePosting :execrows
UPDATE billing.credit_notes SET ledger_transaction_id = sqlc.arg(ledger_transaction_id), version = version + 1
WHERE id = sqlc.arg(id) AND ledger_transaction_id IS NULL;

-- CreateLapseCreditNote is the credit note billing raises itself when a
-- payment window lapses (task 10.5, OQ-54): no maker; issued at once.
-- name: CreateLapseCreditNote :one
INSERT INTO billing.credit_notes (id, tenant_id, invoice_id, reason, net_minor, tax_minor, receivable_minor,
  wallet_credit_minor, status, raised_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, 0, 'pending_approval', 'lapse')
RETURNING *;

-- name: FindLapseCreditNote :one
SELECT id FROM billing.credit_notes WHERE invoice_id = $1 AND raised_by = 'lapse' AND status = 'issued';
