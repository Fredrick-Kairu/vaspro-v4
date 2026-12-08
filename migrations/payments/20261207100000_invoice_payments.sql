-- +goose Up
-- Pay now on VASPRO's invoices (task 9.7-2, data model §6 and §7): an
-- invoice's intent says what its posting credits, the client's
-- receivable for an invoice or its main wallet for a top-up request, as
-- billing answered when the page asked.
ALTER TABLE payments.payment_intents ADD COLUMN credits text
  CHECK (credits IN ('receivable', 'main_wallet'));
ALTER TABLE payments.payment_intents ADD CONSTRAINT payment_intents_invoice_credits
  CHECK ((purpose = 'invoice') = (credits IS NOT NULL));

-- +goose Down
ALTER TABLE payments.payment_intents DROP CONSTRAINT payment_intents_invoice_credits;
ALTER TABLE payments.payment_intents DROP COLUMN credits;
