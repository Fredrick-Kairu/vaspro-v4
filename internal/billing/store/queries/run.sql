-- ListDueClients finds, as billing_system, every client with an item
-- whose next billing date has come in its own zone. The run decides each
-- one's cycle; this only narrows who to look at.
-- name: ListDueClients :many
SELECT p.tenant_id FROM billing.billing_profiles p
WHERE EXISTS (
    SELECT 1 FROM billing.billable_assets a
    WHERE a.tenant_id = p.tenant_id
      AND a.next_bill_on <= (sqlc.arg(at)::timestamptz AT TIME ZONE p.timezone)::date
      AND (a.status <> 'released' OR a.released_on > a.next_bill_on))
   OR EXISTS (
    SELECT 1 FROM billing.subscriptions s
    WHERE s.tenant_id = p.tenant_id AND s.status = 'active'
      AND s.next_bill_on <= (sqlc.arg(at)::timestamptz AT TIME ZONE p.timezone)::date)
ORDER BY p.tenant_id;

-- LockClientBilling serialises billing one client (transaction advisory
-- lock), so two runs never bill it at once.
-- name: LockClientBilling :exec
SELECT pg_advisory_xact_lock(hashtextextended('billing.client:' || sqlc.arg(tenant_id)::uuid::text, 0));

-- name: ListDueAssets :many
SELECT * FROM billing.billable_assets
WHERE next_bill_on <= sqlc.arg(on_or_before)::date
  AND (status <> 'released' OR released_on > next_bill_on)
ORDER BY billing_starts_on, id
FOR UPDATE;

-- name: ListDueSubscriptions :many
SELECT s.id, s.kind, s.topup_minor, s.next_bill_on, p.name AS plan_name, p.currency AS plan_currency,
  p.price_minor AS plan_price_minor, p.prices_include_tax AS plan_prices_include_tax, p.interval AS plan_interval
FROM billing.subscriptions s
LEFT JOIN billing.plans p ON p.id = s.plan_id
WHERE s.status = 'active' AND s.next_bill_on <= sqlc.arg(on_or_before)::date
ORDER BY s.started_on, s.id
FOR UPDATE OF s;

-- name: SetAssetNextBill :exec
UPDATE billing.billable_assets SET next_bill_on = $2, version = version + 1 WHERE id = $1;

-- name: SetSubscriptionNextBill :exec
UPDATE billing.subscriptions SET next_bill_on = $2 WHERE id = $1;

-- AddInvoiceLineOnce adds a line unless its item is already billed for
-- any of its period (invoice_lines_once): 0 rows when it is.
-- name: AddInvoiceLineOnce :execrows
INSERT INTO billing.invoice_lines (id, invoice_id, tenant_id, line_no, item_type, item_id, description, quantity,
  unit_price_minor, proration, net_minor, tax_code, tax_rate, tax_minor, service_period, revenue_code)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
ON CONFLICT DO NOTHING;

-- name: NextLineNo :one
SELECT (coalesce(max(line_no), 0) + 1)::smallint FROM billing.invoice_lines WHERE invoice_id = $1;

-- RecomputeDraftTotals sets a draft's totals from its lines.
-- name: RecomputeDraftTotals :exec
UPDATE billing.invoices i
SET subtotal_minor = t.net, tax_minor = t.tax, total_minor = t.net + t.tax, version = i.version + 1
FROM (SELECT coalesce(sum(net_minor), 0)::bigint AS net, coalesce(sum(tax_minor), 0)::bigint AS tax
      FROM billing.invoice_lines WHERE invoice_id = sqlc.arg(id)) t
WHERE i.id = sqlc.arg(id) AND i.status = 'draft';
