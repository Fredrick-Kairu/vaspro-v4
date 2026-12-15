-- +goose Up
-- Wallet alerts, late captures and uncollected charges (task 11.7, data
-- model §5).
--
-- wallet_alerts: one row per service wallet once it has a low-balance
-- level or has been empty. wallet.low_balance goes out once when the
-- wallet's available tokens fall below its level (low_armed then false)
-- and again only after they've risen back above it; wallet.empty when a
-- hold is refused for tokens or available reaches 0. Each event at most
-- once an hour (last_low_at, last_empty_at). A level a client set is
-- never replaced by one the system computes (level_set_by).
CREATE TABLE ledger.wallet_alerts (
  account_id     uuid PRIMARY KEY REFERENCES ledger.accounts (id),
  tenant_id      uuid NOT NULL,
  level_tokens   numeric(18,6) CHECK (level_tokens > 0),
  level_set_by   text CHECK (level_set_by IN ('system', 'client')),
  level_set_at   timestamptz,
  state          text NOT NULL DEFAULT 'none' CHECK (state IN ('none', 'low_balance', 'empty')),
  low_armed      boolean NOT NULL DEFAULT true,
  last_low_at    timestamptz,
  last_empty_at  timestamptz,
  CONSTRAINT wallet_alerts_level_whole CHECK (
    (level_tokens IS NULL) = (level_set_by IS NULL) AND (level_tokens IS NULL) = (level_set_at IS NULL))
);

-- An expired token hold captured late because the wallet still covered
-- it (CaptureHold after expiry, or an uncollected charge collected).
ALTER TABLE ledger.holds ADD COLUMN captured_late boolean NOT NULL DEFAULT false;
ALTER TABLE ledger.holds ADD CONSTRAINT holds_captured_late CHECK (NOT captured_late OR status = 'captured');

-- uncollected_charges: an expired token hold's capture the wallet
-- couldn't cover. Collected (a late capture of its hold) when the wallet
-- next covers it, oldest first, or written off by staff, maker and
-- checker apart, each with a fresh step-up. One per hold.
CREATE TABLE ledger.uncollected_charges (
  id                 uuid PRIMARY KEY,
  tenant_id          uuid NOT NULL,
  account_id         uuid NOT NULL REFERENCES ledger.accounts (id),
  hold_id            uuid NOT NULL UNIQUE REFERENCES ledger.holds (id),
  tokens             numeric(18,6) NOT NULL CHECK (tokens > 0),
  events             bigint NOT NULL CHECK (events > 0),
  status             text NOT NULL CHECK (status IN ('open', 'collected', 'write_off_requested', 'written_off')),
  created_at         timestamptz NOT NULL,
  collected_at       timestamptz,
  requested_by       uuid,
  request_reason     text,
  requested_at       timestamptz,
  decided_by         uuid,
  decided_at         timestamptz,
  CONSTRAINT uncollected_collected CHECK ((status = 'collected') = (collected_at IS NOT NULL)),
  CONSTRAINT uncollected_requested CHECK (status <> 'write_off_requested' OR
    (requested_by IS NOT NULL AND request_reason IS NOT NULL AND requested_at IS NOT NULL AND decided_by IS NULL)),
  CONSTRAINT uncollected_written_off CHECK ((status = 'written_off') = (decided_by IS NOT NULL AND decided_at IS NOT NULL)),
  CONSTRAINT uncollected_maker_checker CHECK (decided_by IS NULL OR decided_by <> requested_by)
);
CREATE INDEX uncollected_open ON ledger.uncollected_charges (account_id, created_at)
  WHERE status IN ('open', 'write_off_requested');

-- Every change to an uncollected charge, append-only: the audit trail.
CREATE TABLE ledger.uncollected_charge_changes (
  id          uuid PRIMARY KEY,
  tenant_id   uuid NOT NULL,
  charge_id   uuid NOT NULL REFERENCES ledger.uncollected_charges (id),
  change      text NOT NULL CHECK (change IN ('recorded', 'collected', 'write_off_requested',
                'written_off', 'write_off_rejected', 'write_off_voided')),
  from_status text,
  to_status   text NOT NULL,
  actor       uuid,                          -- the staff member; NULL for the ledger itself
  reason      text,
  at          timestamptz NOT NULL
);
CREATE INDEX uncollected_charge_changes_charge ON ledger.uncollected_charge_changes (charge_id, at);

GRANT SELECT, INSERT, UPDATE ON ledger.wallet_alerts, ledger.uncollected_charges TO ledger_service;
GRANT SELECT, INSERT ON ledger.uncollected_charge_changes TO ledger_service;

ALTER TABLE ledger.wallet_alerts ENABLE ROW LEVEL SECURITY;
ALTER TABLE ledger.wallet_alerts FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ledger.wallet_alerts
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE ledger.uncollected_charges ENABLE ROW LEVEL SECURITY;
ALTER TABLE ledger.uncollected_charges FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ledger.uncollected_charges
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE ledger.uncollected_charge_changes ENABLE ROW LEVEL SECURITY;
ALTER TABLE ledger.uncollected_charge_changes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ledger.uncollected_charge_changes
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);

-- Collection after each settlement window finds the wallets with open
-- charges across clients as ledger_settlement, then collects each in its
-- tenant's transaction (2.9's pattern).
GRANT SELECT ON ledger.uncollected_charges TO ledger_settlement;
CREATE POLICY settlement_read ON ledger.uncollected_charges
  FOR SELECT TO ledger_settlement
  USING (status IN ('open', 'write_off_requested'));

-- Staff list charges across clients (finance's queue), as
-- ledger_reversal_review lists reversals; deciding runs in the client's
-- own transaction.
CREATE ROLE ledger_uncollected_review NOLOGIN;
GRANT USAGE ON SCHEMA ledger TO ledger_uncollected_review;
GRANT SELECT ON ledger.uncollected_charges, ledger.uncollected_charge_changes TO ledger_uncollected_review;
CREATE POLICY uncollected_review_read ON ledger.uncollected_charges
  FOR SELECT TO ledger_uncollected_review
  USING (true);
CREATE POLICY uncollected_review_read ON ledger.uncollected_charge_changes
  FOR SELECT TO ledger_uncollected_review
  USING (true);
GRANT ledger_uncollected_review TO ledger_service WITH INHERIT FALSE;
GRANT ledger_uncollected_review TO CURRENT_USER WITH INHERIT FALSE;

-- +goose Down
DROP POLICY uncollected_review_read ON ledger.uncollected_charge_changes;
DROP POLICY uncollected_review_read ON ledger.uncollected_charges;
REVOKE SELECT ON ledger.uncollected_charges, ledger.uncollected_charge_changes FROM ledger_uncollected_review;
REVOKE USAGE ON SCHEMA ledger FROM ledger_uncollected_review;
DROP ROLE ledger_uncollected_review;
DROP POLICY settlement_read ON ledger.uncollected_charges;
REVOKE SELECT ON ledger.uncollected_charges FROM ledger_settlement;
DROP TABLE ledger.uncollected_charge_changes;
DROP TABLE ledger.uncollected_charges;
ALTER TABLE ledger.holds DROP CONSTRAINT holds_captured_late;
ALTER TABLE ledger.holds DROP COLUMN captured_late;
DROP TABLE ledger.wallet_alerts;
