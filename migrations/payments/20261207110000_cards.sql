-- +goose Up
-- Card payments (task 9.7b-1, data model §7, OQ-45/OQ-51). Cards are
-- taken only on the provider's hosted page: no card number, CVV or
-- expiry reaches VASPRO. A saved card is the provider's reusable token,
-- sealed with Envelope, and what's needed to show it.
CREATE TABLE payments.card_payment_methods (     -- a card a client saved for auto-pay
  id                  uuid PRIMARY KEY,
  tenant_id           uuid NOT NULL,
  environment         text NOT NULL CHECK (environment IN ('live', 'sandbox')),
  provider            text NOT NULL CHECK (provider IN ('dpo', 'pesapal', 'paystack', 'fake')),
  token_ciphertext    bytea NOT NULL,          -- the provider's reusable token, sealed with Envelope
  kms_key_id          text NOT NULL,
  brand               text NOT NULL,           -- visa, mastercard ...
  last4               char(4) NOT NULL CHECK (last4 ~ '^[0-9]{4}$'),
  exp_month           smallint NOT NULL CHECK (exp_month BETWEEN 1 AND 12),
  exp_year            smallint NOT NULL CHECK (exp_year BETWEEN 2000 AND 2100),
  first_intent_id     uuid NOT NULL,           -- the customer-initiated, 3-D Secure payment that saved it
  consented_by        uuid NOT NULL,           -- the user who ticked "save card for auto-pay"
  payer_email         text,                    -- task 9.7b-2: the customer the provider saved it under (Paystack charges by it)
  consented_at        timestamptz NOT NULL,
  status              text NOT NULL CHECK (status IN ('active', 'removed', 'expired')),
  removed_at          timestamptz,
  created_at          timestamptz NOT NULL DEFAULT now(),
  UNIQUE (id, tenant_id),
  UNIQUE (first_intent_id),                    -- one card from one payment
  CHECK ((status = 'removed') = (removed_at IS NOT NULL)),
  CHECK (environment = 'sandbox' OR provider <> 'fake'),   -- the fake never holds a live card
  CHECK (environment = 'live' OR provider = 'fake')        -- sandbox never reaches a real provider
);
CREATE INDEX card_payment_methods_tenant ON payments.card_payment_methods (tenant_id) WHERE status = 'active';

ALTER TABLE payments.card_payment_methods ENABLE ROW LEVEL SECURITY;
ALTER TABLE payments.card_payment_methods FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON payments.card_payment_methods
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
-- The token is never rewritten; a card is removed, never deleted.
GRANT SELECT, INSERT ON payments.card_payment_methods TO payments_service;
GRANT UPDATE (status, removed_at) ON payments.card_payment_methods TO payments_service;

-- A card intent: which provider, its reference there, the fee the payer
-- pays on top where VASPRO adds it (OQ-51), and either the consent to
-- save the card (with who gave it) or the saved card it charges.
ALTER TABLE payments.payment_intents
  ADD COLUMN card_provider text CHECK (card_provider IN ('dpo', 'pesapal', 'paystack', 'fake')),
  ADD COLUMN provider_reference text,
  ADD COLUMN fee_minor bigint NOT NULL DEFAULT 0 CHECK (fee_minor >= 0),
  ADD COLUMN save_card boolean NOT NULL DEFAULT false,
  ADD COLUMN requested_by uuid,
  ADD COLUMN card_payment_method_id uuid;
ALTER TABLE payments.payment_intents
  ADD CONSTRAINT payment_intents_card CHECK ((method = 'card') = (card_provider IS NOT NULL)),
  ADD CONSTRAINT payment_intents_card_fee CHECK (method = 'card' OR fee_minor = 0),
  ADD CONSTRAINT payment_intents_save_card CHECK (NOT save_card OR (method = 'card' AND requested_by IS NOT NULL
    AND card_payment_method_id IS NULL)),
  ADD CONSTRAINT payment_intents_saved_card CHECK (card_payment_method_id IS NULL OR method = 'card');
CREATE UNIQUE INDEX payment_intents_provider_reference ON payments.payment_intents (card_provider, provider_reference)
  WHERE provider_reference IS NOT NULL;
GRANT UPDATE (provider_reference) ON payments.payment_intents TO payments_service;

-- Task 9.7b-2: the card providers' merchant credentials (Paystack's
-- secret key; Pesapal's consumer key and secret, and its registered IPN's
-- ID; DPO's company token and service type), sealed like Daraja's.
ALTER TABLE payments.rail_credentials DROP CONSTRAINT rail_credentials_kind_check;
ALTER TABLE payments.rail_credentials ADD CONSTRAINT rail_credentials_kind_check CHECK (kind IN ('app_key', 'app_secret', 'passkey',
  'initiator_name', 'initiator_password', 'api_key', 'certificate',
  'secret_key', 'consumer_key', 'consumer_secret', 'ipn_id', 'company_token', 'service_type'));

-- +goose Down
DELETE FROM payments.rail_credentials WHERE kind IN ('secret_key', 'consumer_key', 'consumer_secret', 'ipn_id', 'company_token', 'service_type');
ALTER TABLE payments.rail_credentials DROP CONSTRAINT rail_credentials_kind_check;
ALTER TABLE payments.rail_credentials ADD CONSTRAINT rail_credentials_kind_check CHECK (kind IN ('app_key', 'app_secret', 'passkey',
  'initiator_name', 'initiator_password', 'api_key', 'certificate'));
REVOKE UPDATE (provider_reference) ON payments.payment_intents FROM payments_service;
DROP INDEX payments.payment_intents_provider_reference;
ALTER TABLE payments.payment_intents
  DROP CONSTRAINT payment_intents_saved_card,
  DROP CONSTRAINT payment_intents_save_card,
  DROP CONSTRAINT payment_intents_card_fee,
  DROP CONSTRAINT payment_intents_card,
  DROP COLUMN card_payment_method_id,
  DROP COLUMN requested_by,
  DROP COLUMN save_card,
  DROP COLUMN fee_minor,
  DROP COLUMN provider_reference,
  DROP COLUMN card_provider;
DROP TABLE payments.card_payment_methods;
