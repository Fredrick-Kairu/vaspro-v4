-- name: RecordEtimsSubmission :one
INSERT INTO billing.etims_submissions (id, tenant_id, document_type, document_id, attempt, request, outcome)
VALUES ($1, $2, $3, $4, $5, $6, 'pending')
RETURNING *;

-- name: ListEtimsSubmissions :many
SELECT * FROM billing.etims_submissions WHERE document_type = $1 AND document_id = $2 ORDER BY attempt;

-- name: RecordEtimsAttempt :exec
-- One attempt at KRA, as sent and answered (task 9.10a).
INSERT INTO billing.etims_submissions (id, tenant_id, document_type, document_id, attempt, request, response, outcome, submitted_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: CountEtimsAttempts :one
SELECT count(*)::int FROM billing.etims_submissions WHERE document_type = $1 AND document_id = $2;

-- name: GetEtimsDevice :one
SELECT * FROM billing.etims_devices WHERE country_code = $1;

-- name: UpsertEtimsDevice :exec
-- The ops CLI's initialisation: a device again keeps its invoice numbers.
INSERT INTO billing.etims_devices (country_code, tin, branch_id, device_serial, cmc_key_ciphertext, kms_key_id, sdc_id, mrc_no,
  initialized_by, initialized_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (country_code) DO UPDATE SET tin = EXCLUDED.tin, branch_id = EXCLUDED.branch_id, device_serial = EXCLUDED.device_serial,
  cmc_key_ciphertext = EXCLUDED.cmc_key_ciphertext, kms_key_id = EXCLUDED.kms_key_id, sdc_id = EXCLUDED.sdc_id, mrc_no = EXCLUDED.mrc_no,
  initialized_by = EXCLUDED.initialized_by, initialized_at = EXCLUDED.initialized_at, version = billing.etims_devices.version + 1;

-- name: TakeEtimsInvoiceNo :one
-- The device's next invoice number, under the row's lock: one gapless
-- sequence for invoices and credit notes.
UPDATE billing.etims_devices SET next_invoice_no = next_invoice_no + 1, version = version + 1
WHERE country_code = $1
RETURNING (next_invoice_no - 1)::bigint AS taken;

-- name: ListEtimsDue :many
-- As billing_system: invoices and credit notes waiting for KRA whose
-- next attempt is due, oldest first.
SELECT 'invoice'::text AS document_type, id, tenant_id, coalesce(etims_next_attempt_at, issued_at)::timestamptz AS due
FROM billing.invoices WHERE etims_status = 'pending' AND (etims_next_attempt_at IS NULL OR etims_next_attempt_at <= $1::timestamptz)
UNION ALL
SELECT 'credit_note'::text, id, tenant_id, coalesce(etims_next_attempt_at, issued_at)::timestamptz
FROM billing.credit_notes WHERE etims_status = 'pending' AND (etims_next_attempt_at IS NULL OR etims_next_attempt_at <= $1::timestamptz)
ORDER BY 4, 2
LIMIT $2;

-- name: ListEtimsFailures :many
-- As billing_system: documents KRA refused or never answered, for staff.
SELECT 'invoice'::text AS document_type, i.id, i.tenant_id, i.number, i.country_code,
  (SELECT count(*) FROM billing.etims_submissions s WHERE s.document_type = 'invoice' AND s.document_id = i.id)::int AS attempts,
  (SELECT s.response FROM billing.etims_submissions s WHERE s.document_type = 'invoice' AND s.document_id = i.id
     ORDER BY s.attempt DESC LIMIT 1) AS last_response
FROM billing.invoices i WHERE i.etims_status = 'failed'
UNION ALL
SELECT 'credit_note'::text, n.id, n.tenant_id, n.number, i.country_code,
  (SELECT count(*) FROM billing.etims_submissions s WHERE s.document_type = 'credit_note' AND s.document_id = n.id)::int,
  (SELECT s.response FROM billing.etims_submissions s WHERE s.document_type = 'credit_note' AND s.document_id = n.id
     ORDER BY s.attempt DESC LIMIT 1)
FROM billing.credit_notes n JOIN billing.invoices i ON i.id = n.invoice_id WHERE n.etims_status = 'failed'
ORDER BY 4
LIMIT 200;

-- name: SetInvoiceEtimsNo :exec
UPDATE billing.invoices SET etims_invoice_no = $2, version = version + 1 WHERE id = $1 AND etims_invoice_no IS NULL;

-- name: SetCreditNoteEtimsNo :exec
UPDATE billing.credit_notes SET etims_invoice_no = $2, version = version + 1 WHERE id = $1 AND etims_invoice_no IS NULL;

-- name: SetInvoiceEtims :exec
-- KRA's answer on an invoice: accepted with its receipt, failed, or
-- pending until the next attempt.
UPDATE billing.invoices SET etims_status = sqlc.arg(status), etims_number = sqlc.arg(number), etims_signature = sqlc.arg(signature),
  etims_receipt = sqlc.arg(receipt), etims_next_attempt_at = sqlc.arg(next_attempt_at),
  etims_first_attempt_at = sqlc.arg(first_attempt_at), version = version + 1
WHERE id = sqlc.arg(id);

-- name: SetCreditNoteEtims :exec
UPDATE billing.credit_notes SET etims_status = sqlc.arg(status), etims_number = sqlc.arg(number), etims_signature = sqlc.arg(signature),
  etims_receipt = sqlc.arg(receipt), etims_next_attempt_at = sqlc.arg(next_attempt_at),
  etims_first_attempt_at = sqlc.arg(first_attempt_at), version = version + 1
WHERE id = sqlc.arg(id);

-- name: FindCreditNoteEtims :one
-- As billing_system: whose a credit note is, and its eTIMS status.
SELECT n.tenant_id, n.etims_status FROM billing.credit_notes n WHERE n.id = $1;

-- name: FindInvoiceEtims :one
SELECT i.tenant_id, i.etims_status FROM billing.invoices i WHERE i.id = $1;
