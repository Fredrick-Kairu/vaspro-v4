-- +goose Up
-- Sandbox wallets (task 8.2b, data model §12, OQ-35/OQ-36).

-- Sandbox issuance is debit-normal, like provider clearing: it is what
-- VASPRO has issued as sandbox money. VASPRO's (is_client_owned is
-- unchanged, so accounts_owner keeps it tenant-less).
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ledger.normal_side(t ledger.account_type) RETURNS char(1)
LANGUAGE plpgsql IMMUTABLE STRICT AS $$
BEGIN
  CASE t
    WHEN 'main_wallet', 'service_wallet', 'bonus', 'revenue_share_payable', 'commission_payable',
         'suspense', 'reversal_clearing', 'revenue', 'tax_payable' THEN RETURN 'C';
    WHEN 'receivable', 'provider_clearing', 'sandbox_issuance' THEN RETURN 'D';
  END CASE;
END $$;
-- +goose StatementEnd

-- An account's environment follows its currency, so it can't disagree.
ALTER TABLE ledger.accounts
  ADD COLUMN environment text NOT NULL
    GENERATED ALWAYS AS (CASE WHEN currency = 'XTS' THEN 'sandbox' ELSE 'live' END) STORED,
  ADD CONSTRAINT accounts_sandbox_issuance CHECK (type <> 'sandbox_issuance' OR currency = 'XTS'),
  ADD CONSTRAINT accounts_no_sandbox_tax CHECK (type <> 'tax_payable' OR currency <> 'XTS');

-- A transaction's lines are all sandbox money or none (domain's
-- validateEnvironment is the first check; this is the backstop).
-- +goose StatementBegin
CREATE FUNCTION ledger.check_transaction_one_environment() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  IF (SELECT count(DISTINCT currency = 'XTS') FROM ledger.entries WHERE transaction_id = NEW.transaction_id) > 1 THEN
    RAISE EXCEPTION 'ledger: transaction % mixes sandbox money with live money', NEW.transaction_id
      USING ERRCODE = 'check_violation';
  END IF;
  RETURN NULL;
END $$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER entries_one_environment
  AFTER INSERT ON ledger.entries
  DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW EXECUTE FUNCTION ledger.check_transaction_one_environment();

-- The month's sandbox credit, once per account and month in its zone
-- (OQ-36): the primary key decides two first-of-month requests.
-- transaction_id is NULL when the wallet already held the level.
CREATE TABLE ledger.sandbox_credits (
  tenant_id       uuid NOT NULL,
  month           text NOT NULL CHECK (month ~ '^[0-9]{4}-(0[1-9]|1[0-2])$'),
  amount_minor    bigint NOT NULL CHECK (amount_minor >= 0),
  transaction_id  uuid REFERENCES ledger.transactions (id),
  created_at      timestamptz NOT NULL,
  PRIMARY KEY (tenant_id, month),
  CHECK ((amount_minor > 0) = (transaction_id IS NOT NULL))
);
ALTER TABLE ledger.sandbox_credits ENABLE ROW LEVEL SECURITY;
ALTER TABLE ledger.sandbox_credits FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ledger.sandbox_credits
  USING (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
GRANT SELECT, INSERT ON ledger.sandbox_credits TO ledger_service;

-- +goose Down
DROP TABLE ledger.sandbox_credits;
DROP TRIGGER entries_one_environment ON ledger.entries;
DROP FUNCTION ledger.check_transaction_one_environment();
ALTER TABLE ledger.accounts
  DROP CONSTRAINT accounts_no_sandbox_tax,
  DROP CONSTRAINT accounts_sandbox_issuance,
  DROP COLUMN environment;
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ledger.normal_side(t ledger.account_type) RETURNS char(1)
LANGUAGE plpgsql IMMUTABLE STRICT AS $$
BEGIN
  CASE t
    WHEN 'main_wallet', 'service_wallet', 'bonus', 'revenue_share_payable', 'commission_payable',
         'suspense', 'reversal_clearing', 'revenue', 'tax_payable' THEN RETURN 'C';
    WHEN 'receivable', 'provider_clearing' THEN RETURN 'D';
  END CASE;
END $$;
-- +goose StatementEnd
