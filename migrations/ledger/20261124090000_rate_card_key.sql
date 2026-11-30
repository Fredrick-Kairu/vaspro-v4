-- +goose Up

-- Task 7.6: one rate card per client (or the standard, NULL), service,
-- country, operator (or any, NULL), variant (or any, NULL) and start date,
-- so the packs' sync can't insert a standard card twice from two replicas
-- (ON CONFLICT DO NOTHING). An addition to data model §5. No data changes:
-- nothing has written a rate card yet.
CREATE UNIQUE INDEX rate_cards_key ON ledger.rate_cards
  (tenant_id, service_code, country_code, operator_code, variant, effective_from) NULLS NOT DISTINCT;

-- +goose Down
DROP INDEX ledger.rate_cards_key;
