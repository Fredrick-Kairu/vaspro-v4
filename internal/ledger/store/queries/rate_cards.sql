-- name: CreateRateCard :one
INSERT INTO ledger.rate_cards
  (id, tenant_id, service_code, country_code, operator_code, variant, tokens_per_event, prices_include_tax, effective_from, effective_to)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING *;

-- name: GetRateCard :one
SELECT * FROM ledger.rate_cards WHERE id = $1;

-- name: CreateStandardRateCardIfNew :exec
-- As ledger_system, from the packs (task 7.6). A card already there is
-- left alone; the caller compares it.
INSERT INTO ledger.rate_cards
  (id, tenant_id, service_code, country_code, operator_code, variant, tokens_per_event, prices_include_tax, effective_from)
VALUES ($1, NULL, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (tenant_id, service_code, country_code, operator_code, variant, effective_from) DO NOTHING;

-- name: GetStandardRateCard :one
SELECT * FROM ledger.rate_cards
WHERE tenant_id IS NULL AND service_code = $1 AND country_code = $2
  AND operator_code IS NOT DISTINCT FROM sqlc.narg(operator_code)
  AND variant IS NOT DISTINCT FROM sqlc.narg(variant)
  AND effective_from = $3;

-- name: FindRateCard :one
-- The card in force at $3 for a tenant (task 7.6): the client's own
-- exception before the standard, a named operator before any, a named
-- variant before any, then the latest start. RLS shows only the
-- tenant's own cards and the standard ones.
SELECT * FROM ledger.rate_cards
WHERE service_code = $1 AND country_code = $2
  AND (operator_code IS NULL OR operator_code = sqlc.narg(operator_code))
  AND (variant IS NULL OR variant = sqlc.narg(variant))
  AND effective_from <= $3 AND (effective_to IS NULL OR effective_to > $3)
ORDER BY (tenant_id IS NOT NULL) DESC, (operator_code IS NOT NULL) DESC, (variant IS NOT NULL) DESC, effective_from DESC
LIMIT 1;
