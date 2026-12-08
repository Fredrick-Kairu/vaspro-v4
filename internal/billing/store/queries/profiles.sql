-- CreateBillingProfile makes a client's profile once (from tenant.created,
-- OQ-45); a repeated event is pgx.ErrNoRows.
-- name: CreateBillingProfile :one
INSERT INTO billing.billing_profiles (tenant_id, currency, country_code, timezone, billing_email, billing_name,
  payment_terms_days)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (tenant_id) DO NOTHING
RETURNING *;

-- name: GetBillingProfile :one
SELECT * FROM billing.billing_profiles WHERE tenant_id = $1;

-- UpdateBillingProfile changes only the fields given (task 9.2); an
-- empty tax PIN or address clears it.
-- name: UpdateBillingProfile :one
UPDATE billing.billing_profiles
SET billing_day = coalesce(sqlc.narg(billing_day), billing_day),
  billing_email = coalesce(sqlc.narg(billing_email), billing_email),
  billing_name = coalesce(sqlc.narg(billing_name), billing_name),
  tax_pin = CASE WHEN sqlc.narg(tax_pin)::text IS NULL THEN tax_pin ELSE nullif(sqlc.narg(tax_pin)::text, '') END,
  postal_address = CASE WHEN sqlc.narg(postal_address)::text IS NULL THEN postal_address
    ELSE nullif(sqlc.narg(postal_address)::text, '') END,
  auto_pay = coalesce(sqlc.narg(auto_pay), auto_pay),
  auto_pay_sources = coalesce(sqlc.narg(auto_pay_sources)::text[], auto_pay_sources),
  -- The saved card changes with the sources (task 9.7b): named with a
  -- card source, cleared without one.
  auto_pay_card_id = CASE WHEN sqlc.narg(auto_pay_sources)::text[] IS NULL THEN auto_pay_card_id
    ELSE sqlc.narg(auto_pay_card_id)::uuid END,
  version = version + 1, updated_at = sqlc.arg(updated_at)
WHERE tenant_id = sqlc.arg(tenant_id)
RETURNING *;
