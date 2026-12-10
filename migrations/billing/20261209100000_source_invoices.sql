-- +goose Up
-- Another service's one-off invoices (task 10.5, OQ-54): applications'
-- setup fee for an approved code. Additions to data model §6; no data
-- changes.
--
-- An invoice may carry its own payment terms: delivery takes the due date
-- from them instead of the profile's, so an approved code's payment
-- window is its invoice's due date.
ALTER TABLE billing.invoices ADD COLUMN payment_terms_days smallint
  CHECK (payment_terms_days BETWEEN 1 AND 90);
GRANT UPDATE (payment_terms_days) ON billing.invoices TO billing_service;

-- A credit note billing raises itself when a payment window lapses: it
-- only cancels money never paid, so it has no maker or checker (OQ-54).
-- A staff credit note keeps both, as before.
ALTER TABLE billing.credit_notes ADD COLUMN raised_by text NOT NULL DEFAULT 'staff'
  CHECK (raised_by IN ('staff', 'lapse'));
ALTER TABLE billing.credit_notes ALTER COLUMN created_by DROP NOT NULL;
ALTER TABLE billing.credit_notes ADD CONSTRAINT credit_notes_maker_by_source
  CHECK ((raised_by = 'staff') = (created_by IS NOT NULL));
ALTER TABLE billing.credit_notes ADD CONSTRAINT credit_notes_lapse_issued
  CHECK (raised_by = 'staff' OR (approved_by IS NULL AND rejected_by IS NULL AND status <> 'rejected'));

-- The issued CHECK required an approver; a lapse's note has none. It's
-- found by its definition (its name was generated).
-- +goose StatementBegin
DO $$
DECLARE c text;
BEGIN
  SELECT conname INTO STRICT c FROM pg_constraint
  WHERE conrelid = 'billing.credit_notes'::regclass AND contype = 'c'
    AND pg_get_constraintdef(oid) LIKE '%(status = ''issued''::text) = ((approved_by IS NOT NULL)%';
  EXECUTE format('ALTER TABLE billing.credit_notes DROP CONSTRAINT %I', c);
END $$;
-- +goose StatementEnd
ALTER TABLE billing.credit_notes ADD CONSTRAINT credit_notes_issued
  CHECK ((status = 'issued') = ((approved_by IS NOT NULL OR raised_by = 'lapse') AND number IS NOT NULL
         AND issued_at IS NOT NULL AND etims_status IS NOT NULL));

-- +goose Down
ALTER TABLE billing.credit_notes DROP CONSTRAINT credit_notes_issued;
DELETE FROM billing.credit_note_lines l USING billing.credit_notes n WHERE l.credit_note_id = n.id AND n.raised_by = 'lapse';
DELETE FROM billing.credit_notes WHERE raised_by = 'lapse';
ALTER TABLE billing.credit_notes ADD CHECK ((status = 'issued') = (approved_by IS NOT NULL AND number IS NOT NULL
  AND issued_at IS NOT NULL AND etims_status IS NOT NULL));
ALTER TABLE billing.credit_notes DROP CONSTRAINT credit_notes_lapse_issued;
ALTER TABLE billing.credit_notes DROP CONSTRAINT credit_notes_maker_by_source;
ALTER TABLE billing.credit_notes ALTER COLUMN created_by SET NOT NULL;
ALTER TABLE billing.credit_notes DROP COLUMN raised_by;
REVOKE UPDATE (payment_terms_days) ON billing.invoices FROM billing_service;
ALTER TABLE billing.invoices DROP COLUMN payment_terms_days;
