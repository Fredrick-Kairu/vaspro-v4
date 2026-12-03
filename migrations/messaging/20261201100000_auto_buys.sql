-- +goose Up
-- An auto-buy a send's or a batch's token hold made (task 8.2b, OQ-36):
-- recorded so the message's timeline and its send response show the
-- purchase, never a silent one. One parent each, referenced with its
-- tenant (a foreign key ignores RLS).
CREATE TABLE messaging.auto_buys (
  id              uuid PRIMARY KEY,
  tenant_id       uuid NOT NULL,
  message_id      uuid,
  batch_id        uuid,
  tokens          numeric(18,6) NOT NULL CHECK (tokens > 0),
  cost_minor      bigint NOT NULL CHECK (cost_minor > 0),
  currency        char(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
  transaction_id  uuid NOT NULL,                   -- the ledger's purchase
  created_at      timestamptz NOT NULL,
  FOREIGN KEY (message_id, tenant_id) REFERENCES messaging.messages (id, tenant_id),
  FOREIGN KEY (batch_id, tenant_id) REFERENCES messaging.handoff_batches (id, tenant_id),
  CHECK ((message_id IS NULL) <> (batch_id IS NULL)),
  UNIQUE (message_id),
  UNIQUE (batch_id)
);
ALTER TABLE messaging.auto_buys ENABLE ROW LEVEL SECURITY;
ALTER TABLE messaging.auto_buys FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON messaging.auto_buys
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
GRANT SELECT, INSERT ON messaging.auto_buys TO messaging_service;

-- +goose Down
DROP TABLE messaging.auto_buys;
