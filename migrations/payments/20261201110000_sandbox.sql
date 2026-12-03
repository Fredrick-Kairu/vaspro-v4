-- +goose Up
-- The payments sandbox (task 8.2c, data model §12, OQ-35/OQ-37).

-- The STK simulator is a rail of its own: built in, not from a pack, so
-- the rail sync never retires it.
ALTER TABLE payments.rails DROP CONSTRAINT rails_kind_check;
ALTER TABLE payments.rails ADD CONSTRAINT rails_kind_check
  CHECK (kind IN ('mobile_money', 'card', 'bank', 'aggregator', 'value_provider', 'simulator'));
INSERT INTO payments.rails (code, country_code, kind, capabilities, status)
VALUES ('sandbox', NULL, 'simulator', ARRAY['stk', 'status_query'], 'live');

-- VASPRO's sandbox paybill: what sandbox top-ups are paid to. Nothing to
-- verify with a rail, so it's active from the start; it has no
-- credentials and never reaches Daraja.
INSERT INTO payments.rail_accounts (id, tenant_id, rail_code, account_type, number, display_name, uses, status, verified_at)
VALUES ('01900000-0000-7000-8000-000000000001', NULL, 'sandbox', 'paybill', 'SANDBOX', 'VASPRO Sandbox',
        ARRAY['vaspro_topups'], 'active', '2026-12-01T00:00:00Z');

-- An intent's environment follows its currency (XTS: sandbox money), so
-- the two can't disagree; a sandbox intent is paid to the sandbox
-- paybill only (checked by the app; the rail account's rail is the
-- simulator's).
ALTER TABLE payments.payment_intents
  ADD COLUMN environment text NOT NULL
    GENERATED ALWAYS AS (CASE WHEN currency = 'XTS' THEN 'sandbox' ELSE 'live' END) STORED;

-- +goose Down
ALTER TABLE payments.payment_intents DROP COLUMN environment;
DELETE FROM payments.rail_accounts WHERE id = '01900000-0000-7000-8000-000000000001';
DELETE FROM payments.rails WHERE code = 'sandbox';
ALTER TABLE payments.rails DROP CONSTRAINT rails_kind_check;
ALTER TABLE payments.rails ADD CONSTRAINT rails_kind_check
  CHECK (kind IN ('mobile_money', 'card', 'bank', 'aggregator', 'value_provider'));
