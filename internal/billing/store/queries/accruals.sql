-- AddUsageAccrual adds one usage.posted batch to its month's totals
-- (task 9.5): the inbox makes each batch count once.
-- name: AddUsageAccrual :exec
INSERT INTO billing.usage_accruals (tenant_id, period_month, service_code, currency, tokens, net_minor, tax_minor, batches,
  events, receivable_minor)
VALUES ($1, $2, $3, $4, $5, $6, $7, 1, $8, $9)
ON CONFLICT (tenant_id, period_month, service_code, currency) DO UPDATE
SET tokens = billing.usage_accruals.tokens + EXCLUDED.tokens,
    net_minor = billing.usage_accruals.net_minor + EXCLUDED.net_minor,
    tax_minor = billing.usage_accruals.tax_minor + EXCLUDED.tax_minor,
    batches = billing.usage_accruals.batches + 1,
    events = billing.usage_accruals.events + EXCLUDED.events,
    receivable_minor = billing.usage_accruals.receivable_minor + EXCLUDED.receivable_minor;

-- name: ListUsageAccruals :many
SELECT * FROM billing.usage_accruals WHERE period_month = $1 ORDER BY service_code, currency;

-- name: InvoiceExists :one
-- In the client's transaction: whether its invoice with this key exists.
SELECT EXISTS (SELECT 1 FROM billing.invoices WHERE source_key = $1);

-- ListUsageToInvoice: as billing_system, across clients, the months whose
-- usage invoice is due (task 9.5): from the 2nd of the next month in the
-- client's zone, with no usage invoice yet. Oldest first.
-- name: ListUsageToInvoice :many
SELECT DISTINCT a.tenant_id, a.period_month
FROM billing.usage_accruals a
JOIN billing.billing_profiles p ON p.tenant_id = a.tenant_id
WHERE (a.period_month + interval '1 month 1 day')::date <= (sqlc.arg(at)::timestamptz AT TIME ZONE p.timezone)::date
  AND NOT EXISTS (SELECT 1 FROM billing.invoices i
                  WHERE i.tenant_id = a.tenant_id AND i.source_key = 'usage:' || to_char(a.period_month, 'YYYY-MM'))
ORDER BY a.period_month, a.tenant_id;
