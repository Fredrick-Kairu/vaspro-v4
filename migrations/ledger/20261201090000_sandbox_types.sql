-- +goose Up
-- Sandbox money (task 8.2b, data model §12, OQ-35/OQ-36). The new enum
-- values are added on their own: a value added in a transaction can't be
-- used in it, and the next migration uses them.
INSERT INTO ledger.currencies (code, minor_exponent) VALUES ('XTS', 2);
ALTER TYPE ledger.account_type ADD VALUE 'sandbox_issuance';
ALTER TYPE ledger.txn_type ADD VALUE 'sandbox_credit';

-- +goose Down
-- PostgreSQL can't drop an enum value; the types keep them.
DELETE FROM ledger.currencies WHERE code = 'XTS';
