-- +goose Up
-- Billing's issue posting (task 9.6, data model §6, OQ-45): Dr
-- receivable, Cr revenue and VAT payable, key invoice:<invoice>. Added
-- on its own: a value added in a transaction can't be used in it.
ALTER TYPE ledger.txn_type ADD VALUE 'invoice';

-- +goose Down
-- PostgreSQL can't drop an enum value; the type keeps it.
SELECT 1;
