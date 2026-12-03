-- +goose Up
-- The numbers a live API top-up may prompt, per account (task 8.2c-2,
-- OQ-38). Managed in the dashboard only (billing:manage and a fresh
-- step-up); at most 20, checked by the app under a per-account lock.
CREATE TABLE payments.payer_allowlist (
  id          uuid PRIMARY KEY,
  tenant_id   uuid NOT NULL,
  phone_e164  text NOT NULL CHECK (phone_e164 ~ '^\+[1-9][0-9]{7,14}$'),
  created_by  uuid NOT NULL,
  created_at  timestamptz NOT NULL,
  UNIQUE (tenant_id, phone_e164)
);
ALTER TABLE payments.payer_allowlist ENABLE ROW LEVEL SECURITY;
ALTER TABLE payments.payer_allowlist FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON payments.payer_allowlist
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
GRANT SELECT, INSERT, DELETE ON payments.payer_allowlist TO payments_service;

-- +goose Down
DROP TABLE payments.payer_allowlist;
