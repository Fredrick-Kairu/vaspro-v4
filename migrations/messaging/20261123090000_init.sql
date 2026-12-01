-- +goose Up

-- Task 7.1: the messaging schema, copied from data model §11 by script,
-- so it's exact (approved 23 Nov 2026). The correlator (ADR 0014) was
-- started in this same migration ahead of 7.1; it isn't on main.

CREATE SCHEMA messaging;

CREATE SEQUENCE messaging.sms_correlator_seq AS bigint
  START WITH 100000000000000 MINVALUE 100000000000000 MAXVALUE 9999999999999999 NO CYCLE;

CREATE SEQUENCE messaging.campaign_engine_seq AS bigint   -- campaign_id in VASPRO_OUTBOX_API (7.11, OQ-30)
  START WITH 9000000000 MINVALUE 9000000000 MAXVALUE 9999999999 NO CYCLE;

CREATE TYPE messaging.message_status AS ENUM
  ('accepted', 'queued', 'sent', 'delivered', 'failed', 'expired', 'rejected');

CREATE TABLE messaging.campaigns (
  id              uuid PRIMARY KEY,
  tenant_id       uuid NOT NULL,
  name            text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 100),
  status          text NOT NULL CHECK (status IN ('draft', 'scheduled', 'expanding', 'sending', 'completed', 'cancelled', 'failed')),
  audience_type   text NOT NULL CHECK (audience_type IN ('group', 'segment', 'upload')),
  audience_id     uuid NOT NULL,                 -- contacts' group or segment, or messaging's upload
  sender_id       text NOT NULL,
  text            text,                          -- NULL after retention
  purpose         text NOT NULL CHECK (purpose IN ('transactional', 'promotional')),
  environment     text NOT NULL DEFAULT 'live' CHECK (environment IN ('live', 'sandbox')),   -- the credential's (7.13)
  outside_window  text NOT NULL DEFAULT 'queue' CHECK (outside_window IN ('queue', 'reject')),
  on_shortfall    text NOT NULL DEFAULT 'cancel' CHECK (on_shortfall IN ('cancel', 'send_partial')),   -- 7.11
  pace            int NOT NULL DEFAULT 60 CHECK (pace BETWEEN 1 AND 6000),   -- hand-off batches a minute
  engine_id       bigint NOT NULL UNIQUE DEFAULT nextval('messaging.campaign_engine_seq')
                  CHECK (engine_id BETWEEN 9000000000 AND 9999999999),
  encoding        text NOT NULL CHECK (encoding IN ('gsm7', 'ucs2')),
  segments        int NOT NULL CHECK (segments BETWEEN 1 AND 15),
  scheduled_at    timestamptz,
  started_at      timestamptz,                   -- the up-front check ran
  planned         int CHECK (planned >= 0),      -- recipients it allowed; expansion stops there
  expand_cursor   text,                          -- where expansion resumes: contacts' cursor or the file's row
  next_batch_at   timestamptz,                   -- pacing, or the send window's next opening
  expanded_at     timestamptz,                   -- expansion ended
  reason_code     text CHECK (reason_code ~ '^(VAL|CMP|LIM|BAL|RTE|KYC)-[0-9]{4}$'),   -- why it failed or stopped early
  recipients      int NOT NULL DEFAULT 0,        -- expanded so far
  accepted        int NOT NULL DEFAULT 0,
  rejected        int NOT NULL DEFAULT 0,
  delivered       int NOT NULL DEFAULT 0,
  failed          int NOT NULL DEFAULT 0,
  expired         int NOT NULL DEFAULT 0,
  created_by      uuid,                          -- user, or NULL for an API client
  api_client_id   uuid,
  created_at      timestamptz NOT NULL DEFAULT now(),
  finished_at     timestamptz,
  updated_at      timestamptz NOT NULL DEFAULT now(),
  version         int NOT NULL DEFAULT 1,
  UNIQUE (id, tenant_id),
  CHECK ((status IN ('completed', 'cancelled', 'failed')) = (finished_at IS NOT NULL)),
  CHECK (status <> 'failed' OR reason_code IS NOT NULL),
  CHECK ((status IN ('draft', 'scheduled')) = (started_at IS NULL) OR status IN ('cancelled', 'failed')),
  CHECK (expanded_at IS NULL OR status IN ('sending', 'completed', 'cancelled'))
);
CREATE INDEX campaigns_due ON messaging.campaigns (coalesce(next_batch_at, scheduled_at)) WHERE status IN ('scheduled', 'expanding');
CREATE INDEX campaigns_sending ON messaging.campaigns (updated_at) WHERE status = 'sending';
CREATE INDEX campaigns_tenant_created ON messaging.campaigns (tenant_id, created_at DESC, id DESC);

CREATE TABLE messaging.handoff_batches (        -- a campaign's hand-off unit and its hold
  id              uuid PRIMARY KEY,
  tenant_id       uuid NOT NULL,
  campaign_id     uuid NOT NULL,
  messages        int NOT NULL CHECK (messages BETWEEN 1 AND 1000),
  tokens          numeric(18,6) NOT NULL CHECK (tokens > 0),
  status          text NOT NULL CHECK (status IN ('held', 'handed_off', 'failed', 'settled')),
  handoff_attempts int NOT NULL DEFAULT 0,       -- 7.11: retried whole, same correlators
  settled_at      timestamptz,                   -- its hold captured or released
  created_at      timestamptz NOT NULL DEFAULT now(),
  UNIQUE (id, tenant_id),
  FOREIGN KEY (campaign_id, tenant_id) REFERENCES messaging.campaigns (id, tenant_id),
  CHECK ((status = 'settled') = (settled_at IS NOT NULL))
);
CREATE INDEX handoff_batches_held ON messaging.handoff_batches (created_at) WHERE status = 'held';
CREATE INDEX handoff_batches_unsettled ON messaging.handoff_batches (created_at) WHERE status IN ('handed_off', 'failed');

CREATE TABLE messaging.messages (
  id              uuid PRIMARY KEY,              -- msg_…
  tenant_id       uuid NOT NULL,
  correlator      bigint NOT NULL UNIQUE DEFAULT nextval('messaging.sms_correlator_seq')
                  CHECK (correlator BETWEEN 100000000000000 AND 9999999999999999),
  campaign_id     uuid,
  batch_id        uuid,                          -- its hold, for a campaign; NULL: held alone
  client_ref      text CHECK (char_length(client_ref) <= 64),
  recipient       text CHECK (recipient ~ '^\+[1-9][0-9]{6,14}$'),   -- NULL after retention
  recipient_hash  bytea NOT NULL,                -- HMAC-SHA256 under a messaging key
  network         text,                          -- v3's name, from internal/msisdn
  sender_id       text NOT NULL,
  text            text,                          -- NULL after retention
  purpose         text NOT NULL CHECK (purpose IN ('transactional', 'promotional')),
  environment     text NOT NULL DEFAULT 'live' CHECK (environment IN ('live', 'sandbox')),   -- sandbox: the simulator, never the engine (7.13)
  encoding        text NOT NULL CHECK (encoding IN ('gsm7', 'ucs2')),
  segments        int NOT NULL CHECK (segments BETWEEN 1 AND 15),
  tokens          numeric(18,6) NOT NULL CHECK (tokens >= 0),          -- 0 when rejected
  status          messaging.message_status NOT NULL,
  reason_code     text CHECK (reason_code ~ '^(VAL|CMP|LIM|RTE|DLR|BAL|KYC)-[0-9]{4}$'),
  billable        boolean,                       -- set with a final status
  send_after      timestamptz,                   -- a queued promotional message's window
  expires_at      timestamptz,                   -- its deadline: validity from when it could first go (7.10)
  handoff_attempts int NOT NULL DEFAULT 0,
  next_handoff_at timestamptz,                   -- a refused submission waits to be handed off again (7.9)
  sent_at         timestamptz,
  smsc_accepted_at timestamptz,                  -- a report said the SMSC took it (Kannel type 8)
  hold_settled_at timestamptz,                   -- the hold captured or released once final
  final_at        timestamptz,
  redacted_at     timestamptz,
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now(),
  version         int NOT NULL DEFAULT 1,
  UNIQUE (id, tenant_id),
  FOREIGN KEY (campaign_id, tenant_id) REFERENCES messaging.campaigns (id, tenant_id),
  FOREIGN KEY (batch_id, tenant_id) REFERENCES messaging.handoff_batches (id, tenant_id),
  CHECK ((status IN ('delivered', 'failed', 'expired', 'rejected')) = (final_at IS NOT NULL)),
  CHECK ((status IN ('delivered', 'failed', 'expired', 'rejected')) = (billable IS NOT NULL)),
  CHECK (status <> 'rejected' OR (reason_code IS NOT NULL AND tokens = 0 AND billable = false)),
  CHECK (status <> 'delivered' OR reason_code IS NULL),
  CHECK (status NOT IN ('sent', 'delivered', 'expired') OR sent_at IS NOT NULL),   -- a report before the confirm sets sent_at to its time
  CHECK (next_handoff_at IS NULL OR status = 'accepted'),
  CHECK ((status = 'rejected') = (expires_at IS NULL)),
  CHECK (hold_settled_at IS NULL OR status IN ('delivered', 'failed', 'expired')),
  CHECK ((redacted_at IS NULL AND text IS NOT NULL
         AND (recipient IS NOT NULL OR (status = 'rejected' AND reason_code = 'VAL-4020')))
      OR (redacted_at IS NOT NULL AND recipient IS NULL AND text IS NULL))   -- an invalid number has none (7.2)
);
CREATE INDEX messages_tenant_created ON messaging.messages (tenant_id, created_at DESC, id DESC);
CREATE INDEX messages_campaign ON messaging.messages (campaign_id, status) WHERE campaign_id IS NOT NULL;
CREATE UNIQUE INDEX messages_campaign_recipient ON messaging.messages (campaign_id, recipient_hash) WHERE campaign_id IS NOT NULL;   -- once per campaign (7.11)
CREATE INDEX messages_batch ON messaging.messages (batch_id) WHERE batch_id IS NOT NULL;
CREATE INDEX messages_expiring ON messaging.messages (expires_at) WHERE status IN ('accepted', 'queued', 'sent');   -- expiry (7.10)
CREATE INDEX messages_queued ON messaging.messages (send_after) WHERE status = 'queued';
CREATE INDEX messages_accepted ON messaging.messages (created_at) WHERE status = 'accepted';   -- the hand-off worker (7.8)
CREATE INDEX messages_unsettled ON messaging.messages (final_at) WHERE hold_settled_at IS NULL AND status IN ('delivered', 'failed', 'expired');   -- holds to settle (7.9)
CREATE INDEX messages_recipient_hash ON messaging.messages (tenant_id, recipient_hash);

-- A message's number and text only ever change to NULL (redaction), by
-- any role.
-- +goose StatementBegin
CREATE FUNCTION messaging.number_and_text_only_redacted() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  IF (NEW.recipient IS DISTINCT FROM OLD.recipient AND NEW.recipient IS NOT NULL)
     OR (NEW.text IS DISTINCT FROM OLD.text AND NEW.text IS NOT NULL) THEN
    RAISE EXCEPTION 'a message''s number and text are only ever redacted'
      USING ERRCODE = 'check_violation';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER messages_number_and_text_only_redacted
  BEFORE UPDATE OF recipient, text ON messaging.messages
  FOR EACH ROW EXECUTE FUNCTION messaging.number_and_text_only_redacted();

CREATE TABLE messaging.handoffs (               -- the hand-off log, append-only
  id              uuid PRIMARY KEY,
  tenant_id       uuid NOT NULL,
  message_id      uuid,                          -- a single send
  batch_id        uuid,                          -- or a batch
  queue           text NOT NULL,                 -- VASPRO_QUICK_1, VASPRO_OUTBOX_API …
  attempt         int NOT NULL CHECK (attempt >= 1),
  outcome         text NOT NULL CHECK (outcome IN ('confirmed', 'not_routed', 'nacked', 'unconfirmed', 'refused')),
  error           text CHECK (char_length(error) <= 500),     -- never a number or text
  at              timestamptz NOT NULL DEFAULT now(),
  CHECK ((message_id IS NULL) <> (batch_id IS NULL)),
  FOREIGN KEY (message_id, tenant_id) REFERENCES messaging.messages (id, tenant_id),
  FOREIGN KEY (batch_id, tenant_id) REFERENCES messaging.handoff_batches (id, tenant_id)
);

CREATE TABLE messaging.delivery_reports (       -- reports matched to a v4 message; messaging_system only
  id              uuid PRIMARY KEY,
  tenant_id       uuid NOT NULL,
  message_id      uuid NOT NULL,
  source          text NOT NULL CHECK (source ~ '^[a-z][a-z0-9_]{0,31}$'),   -- the parser: kannel_v3
  correlator      bigint NOT NULL,
  report_type     int NOT NULL,                  -- Kannel's %d: 1, 2, 4, 8, 16
  outcome         text NOT NULL CHECK (outcome IN ('delivered', 'failed', 'pending', 'accepted', 'unknown')),
  stat            text CHECK (char_length(stat) <= 32),   -- the stat: value, as reported
  err             text CHECK (char_length(err) <= 32),    -- the err: value, as reported
  reason_code     text CHECK (reason_code ~ '^DLR-[0-9]{4}$'),   -- from the pack, when it failed the message
  effect          text NOT NULL CHECK (effect IN ('delivered', 'failed', 'sent', 'smsc_accepted', 'resubmitted', 'none')),
  value_hash      bytea NOT NULL CHECK (octet_length(value_hash) = 32),   -- SHA-256 of the dlrvalue
  raw             text,                          -- the body as received; NULL after retention
  received_at     timestamptz NOT NULL DEFAULT now(),
  UNIQUE (correlator, report_type, value_hash),  -- a repeat is stored once
  FOREIGN KEY (message_id, tenant_id) REFERENCES messaging.messages (id, tenant_id)
);
CREATE INDEX delivery_reports_message ON messaging.delivery_reports (message_id, received_at);

CREATE TABLE messaging.unmatched_reports (      -- reports with no v4 message; messaging_system only
  id              uuid PRIMARY KEY,
  source          text NOT NULL CHECK (source ~ '^[a-z][a-z0-9_]{0,31}$'),
  reason          text NOT NULL CHECK (reason IN ('missing', 'legacy', 'unknown', 'unparseable')),
  correlator      text CHECK (char_length(correlator) <= 64),   -- as received; NULL when missing
  report_type     int,
  stat            text CHECK (char_length(stat) <= 32),
  err             text CHECK (char_length(err) <= 32),
  value_hash      bytea CHECK (octet_length(value_hash) = 32),
  raw             text,                          -- NULL after retention
  received_at     timestamptz NOT NULL DEFAULT now(),
  UNIQUE NULLS DISTINCT (correlator, report_type, value_hash),
  CHECK ((reason = 'missing') = (correlator IS NULL) OR reason = 'unparseable'),
  CHECK (reason = 'unparseable' OR (report_type IS NOT NULL AND value_hash IS NOT NULL))
);

CREATE TABLE messaging.sandbox_reports (        -- the sandbox simulator's scripted reports; messaging_system only (7.13)
  id              uuid PRIMARY KEY,
  tenant_id       uuid NOT NULL,
  correlator      bigint NOT NULL,               -- the sandbox message's
  report_type     int NOT NULL CHECK (report_type IN (1, 2, 4, 8, 16)),
  dlrvalue        text NOT NULL CHECK (char_length(dlrvalue) <= 4096),
  due_at          timestamptz NOT NULL,          -- when the simulator's operator answers
  delivered_at    timestamptz,                   -- taken through the report intake
  created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX sandbox_reports_due ON messaging.sandbox_reports (due_at) WHERE delivered_at IS NULL;

CREATE TABLE messaging.limits (                 -- client limits (system design §5.1)
  id              uuid PRIMARY KEY,
  tenant_id       uuid NOT NULL,
  scope           text NOT NULL CHECK (scope IN ('account', 'api_client', 'campaign', 'sender_id')),
  scope_ref       text,                          -- NULL for the account
  metric          text NOT NULL CHECK (metric IN ('messages', 'recipients', 'tokens')),
  period          text NOT NULL CHECK (period IN ('day', 'month', 'campaign')),
  value           numeric(18,6) NOT NULL CHECK (value > 0),
  hard            boolean NOT NULL DEFAULT true,
  warn_percent    int NOT NULL DEFAULT 80 CHECK (warn_percent BETWEEN 1 AND 99),
  updated_by      uuid NOT NULL,
  updated_at      timestamptz NOT NULL DEFAULT now(),
  UNIQUE NULLS NOT DISTINCT (tenant_id, scope, scope_ref, metric, period),
  CHECK ((scope = 'account') = (scope_ref IS NULL)),
  CHECK ((period = 'campaign') = (scope = 'campaign'))
);

CREATE TABLE messaging.limit_warnings (         -- once per limit, level and period
  tenant_id       uuid NOT NULL,
  limit_id        uuid NOT NULL REFERENCES messaging.limits ON DELETE CASCADE,
  period_start    date NOT NULL,
  level           text NOT NULL DEFAULT 'warning' CHECK (level IN ('warning', 'exceeded')),   -- 7.12: a soft limit passed too
  warned_at       timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (limit_id, period_start, level)
);

CREATE TABLE messaging.uploads (                -- campaign recipient files (§8, 'transient'; 7.11)
  id                 uuid PRIMARY KEY,
  tenant_id          uuid NOT NULL,
  status             text NOT NULL DEFAULT 'awaiting_upload'
                     CHECK (status IN ('awaiting_upload', 'scanning', 'ready', 'failed', 'expired')),
  file_name          text NOT NULL CHECK (char_length(file_name) BETWEEN 1 AND 255),   -- shown back; never in a path
  content_type       text NOT NULL CHECK (content_type IN ('text/csv',
                       'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet')),
  size_bytes         bigint CHECK (size_bytes > 0),
  sha256             bytea,                        -- of the plaintext
  object_key         text NOT NULL UNIQUE,         -- uploads/transient/<tenant>/<id>
  retention_class    text NOT NULL DEFAULT 'transient' CHECK (retention_class = 'transient'),
  rows_valid         int CHECK (rows_valid >= 0),  -- rows with a valid number, counted when ready
  rows_invalid       int CHECK (rows_invalid >= 0),
  reason_code        text CHECK (reason_code ~ '^VAL-[0-9]{4}$'),
  upload_expires_at  timestamptz NOT NULL,         -- end of the signed upload link
  finished_at        timestamptz,                  -- ready, failed or expired
  delete_after       timestamptz,                  -- NULL while a campaign waits to expand it
  deleted_at         timestamptz,                  -- the file removed; the row stays
  created_by         uuid,                         -- a user, or NULL for an API client
  api_client_id      uuid,
  created_at         timestamptz NOT NULL DEFAULT now(),
  version            int NOT NULL DEFAULT 1,
  UNIQUE (id, tenant_id),
  CHECK ((finished_at IS NULL) = (status IN ('awaiting_upload', 'scanning'))),
  CHECK ((status = 'failed') = (reason_code IS NOT NULL)),
  CHECK ((status = 'ready') = (rows_valid IS NOT NULL AND rows_invalid IS NOT NULL)),
  CHECK (delete_after IS NOT NULL OR status = 'ready')
);
CREATE INDEX uploads_scanning ON messaging.uploads (created_at) WHERE status = 'scanning';
CREATE INDEX uploads_to_purge ON messaging.uploads (delete_after) WHERE deleted_at IS NULL;

ALTER SEQUENCE messaging.sms_correlator_seq OWNED BY messaging.messages.correlator;
ALTER SEQUENCE messaging.campaign_engine_seq OWNED BY messaging.campaigns.engine_id;

CREATE TABLE messaging.outbox_events (
  id            uuid PRIMARY KEY,
  tenant_id     uuid,
  aggregate     text NOT NULL,
  aggregate_id  uuid NOT NULL,
  event_type    text NOT NULL,
  payload       jsonb NOT NULL,
  occurred_at   timestamptz NOT NULL DEFAULT now(),
  published_at  timestamptz
);
CREATE INDEX outbox_unpublished ON messaging.outbox_events (occurred_at) WHERE published_at IS NULL;

CREATE TABLE messaging.idempotency_keys (
  tenant_id     uuid NOT NULL,
  key           text NOT NULL,
  request_hash  bytea NOT NULL,
  status_code   int,
  response      jsonb,
  created_at    timestamptz NOT NULL DEFAULT now(),
  expires_at    timestamptz NOT NULL,
  PRIMARY KEY (tenant_id, key)
);
-- No processed_events: messaging consumes no events yet (§11).

-- Roles (the contacts pattern). messaging_service holds the service's
-- privileges; its login role is granted it and doesn't own the tables,
-- so these grants are a real limit. Updates are by column: a message's
-- tenant, correlator, number, its hash, sender, text, segments and tokens
-- are never rewritten by the service. The hand-off log is insert-only.
-- The service has no grant on delivery_reports.
--
-- messaging_system takes delivery reports, matches them across clients,
-- moves messages to final statuses, expires and redacts. It's NOLOGIN,
-- granted WITH INHERIT FALSE so it applies only inside db.Pool.WithRoleTx
-- (1.8's lesson).
CREATE ROLE messaging_service NOLOGIN;
CREATE ROLE messaging_system NOLOGIN;
GRANT messaging_system TO messaging_service WITH INHERIT FALSE;
GRANT messaging_system TO CURRENT_USER WITH INHERIT FALSE;

GRANT USAGE ON SCHEMA messaging TO messaging_service, messaging_system;
GRANT USAGE ON SEQUENCE messaging.sms_correlator_seq, messaging.campaign_engine_seq TO messaging_service;
GRANT SELECT ON messaging.campaigns, messaging.handoff_batches, messaging.messages, messaging.handoffs,
  messaging.limits, messaging.limit_warnings, messaging.outbox_events, messaging.idempotency_keys,
  messaging.uploads
  TO messaging_service;
GRANT INSERT ON messaging.campaigns, messaging.handoff_batches, messaging.messages, messaging.handoffs,
  messaging.limits, messaging.limit_warnings, messaging.outbox_events, messaging.idempotency_keys,
  messaging.uploads
  TO messaging_service;
GRANT DELETE ON messaging.limits, messaging.idempotency_keys TO messaging_service;
GRANT UPDATE (name, status, audience_type, audience_id, sender_id, text, purpose, outside_window, scheduled_at,
  started_at, planned, expand_cursor, next_batch_at, expanded_at, reason_code,
  recipients, accepted, rejected, delivered, failed, expired, finished_at, updated_at, version)
  ON messaging.campaigns TO messaging_service;
-- A campaign's runner (7.11) confirms an upload, takes it for a campaign
-- and sets when its file goes; the scan and the count are messaging_system's.
GRANT UPDATE (status, delete_after, version) ON messaging.uploads TO messaging_service;
GRANT UPDATE (status) ON messaging.handoff_batches TO messaging_service;
GRANT UPDATE (network, status, reason_code, billable, send_after, handoff_attempts, sent_at, final_at,
  updated_at, version)
  ON messaging.messages TO messaging_service;
GRANT UPDATE (value, hard, warn_percent, updated_by, updated_at) ON messaging.limits TO messaging_service;
GRANT UPDATE ON messaging.outbox_events, messaging.idempotency_keys TO messaging_service;

GRANT SELECT, INSERT ON messaging.delivery_reports, messaging.unmatched_reports TO messaging_system;
GRANT UPDATE (raw) ON messaging.delivery_reports, messaging.unmatched_reports TO messaging_system;   -- retention
GRANT SELECT ON messaging.messages, messaging.campaigns, messaging.handoff_batches, messaging.uploads TO messaging_system;
GRANT UPDATE (status, reason_code, billable, sent_at, final_at, recipient, text, redacted_at, handoff_attempts,
  next_handoff_at, smsc_accepted_at, hold_settled_at, updated_at, version)
  ON messaging.messages TO messaging_system;
-- The hand-off worker (task 7.8) logs each attempt across clients.
GRANT INSERT ON messaging.handoffs TO messaging_system;
GRANT UPDATE (status, delivered, failed, expired, text, finished_at, updated_at, version)
  ON messaging.campaigns TO messaging_system;
GRANT UPDATE (status, handoff_attempts, settled_at) ON messaging.handoff_batches TO messaging_system;
GRANT INSERT ON messaging.outbox_events TO messaging_system;
-- The sandbox simulator's reports (7.13): written at hand-off, delivered
-- through the report intake.
GRANT SELECT, INSERT ON messaging.sandbox_reports TO messaging_system;
GRANT UPDATE (delivered_at) ON messaging.sandbox_reports TO messaging_system;
-- Uploads (7.11): the scan and count across clients, expiry and the sweep.
GRANT UPDATE (status, size_bytes, sha256, rows_valid, rows_invalid, reason_code, finished_at, delete_after,
  deleted_at, version)
  ON messaging.uploads TO messaging_system;

-- Row-level security: the standard policy on every client table (data
-- model §1), plus messaging_system's reach across clients.
ALTER TABLE messaging.campaigns ENABLE ROW LEVEL SECURITY;
ALTER TABLE messaging.campaigns FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON messaging.campaigns
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON messaging.campaigns FOR SELECT TO messaging_system USING (true);
CREATE POLICY system_update ON messaging.campaigns FOR UPDATE TO messaging_system USING (true) WITH CHECK (true);

ALTER TABLE messaging.handoff_batches ENABLE ROW LEVEL SECURITY;
ALTER TABLE messaging.handoff_batches FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON messaging.handoff_batches
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON messaging.handoff_batches FOR SELECT TO messaging_system USING (true);
CREATE POLICY system_update ON messaging.handoff_batches FOR UPDATE TO messaging_system USING (true) WITH CHECK (true);

ALTER TABLE messaging.messages ENABLE ROW LEVEL SECURITY;
ALTER TABLE messaging.messages FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON messaging.messages
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON messaging.messages FOR SELECT TO messaging_system USING (true);
CREATE POLICY system_update ON messaging.messages FOR UPDATE TO messaging_system USING (true) WITH CHECK (true);

ALTER TABLE messaging.handoffs ENABLE ROW LEVEL SECURITY;
ALTER TABLE messaging.handoffs FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON messaging.handoffs
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_insert ON messaging.handoffs FOR INSERT TO messaging_system WITH CHECK (true);

ALTER TABLE messaging.uploads ENABLE ROW LEVEL SECURITY;
ALTER TABLE messaging.uploads FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON messaging.uploads
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON messaging.uploads FOR SELECT TO messaging_system USING (true);
CREATE POLICY system_update ON messaging.uploads FOR UPDATE TO messaging_system USING (true) WITH CHECK (true);

ALTER TABLE messaging.limits ENABLE ROW LEVEL SECURITY;
ALTER TABLE messaging.limits FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON messaging.limits
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE messaging.limit_warnings ENABLE ROW LEVEL SECURITY;
ALTER TABLE messaging.limit_warnings FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON messaging.limit_warnings
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);

-- delivery_reports, unmatched_reports and sandbox_reports: messaging_system only.
ALTER TABLE messaging.sandbox_reports ENABLE ROW LEVEL SECURITY;
ALTER TABLE messaging.sandbox_reports FORCE ROW LEVEL SECURITY;
CREATE POLICY system_write ON messaging.sandbox_reports TO messaging_system USING (true) WITH CHECK (true);
ALTER TABLE messaging.delivery_reports ENABLE ROW LEVEL SECURITY;
ALTER TABLE messaging.delivery_reports FORCE ROW LEVEL SECURITY;
CREATE POLICY system_write ON messaging.delivery_reports TO messaging_system USING (true) WITH CHECK (true);
ALTER TABLE messaging.unmatched_reports ENABLE ROW LEVEL SECURITY;
ALTER TABLE messaging.unmatched_reports FORCE ROW LEVEL SECURITY;
CREATE POLICY system_write ON messaging.unmatched_reports TO messaging_system USING (true) WITH CHECK (true);

-- +goose Down
DROP TABLE messaging.idempotency_keys;
DROP TABLE messaging.outbox_events;
DROP TABLE messaging.uploads;
DROP TABLE messaging.limit_warnings;
DROP TABLE messaging.sandbox_reports;
DROP TABLE messaging.limits;
DROP TABLE messaging.unmatched_reports;
DROP TABLE messaging.delivery_reports;
DROP TABLE messaging.handoffs;
DROP TABLE messaging.messages;   -- drops the sequence it owns and the trigger
DROP FUNCTION messaging.number_and_text_only_redacted();
DROP TABLE messaging.handoff_batches;
DROP TABLE messaging.campaigns;   -- drops campaign_engine_seq
DROP TYPE messaging.message_status;
DROP SCHEMA messaging;
DROP ROLE messaging_system;
DROP ROLE messaging_service;
