-- +goose Up
-- Applications (task 10.1): data model §13's tables, copied from the data
-- model by script, then the outbox, inbox and idempotency keys every
-- schema has, two guards on an item's state, the roles and grants, and
-- row-level security.

CREATE SCHEMA applications;

CREATE TYPE applications.kind AS ENUM ('sender_id', 'shortcode', 'ussd_code');
CREATE TYPE applications.item_state AS ENUM (
  'draft', 'submitted', 'sourcing_options', 'client_choosing', 'applying',
  'approved_awaiting_payment', 'active',
  'rejected', 'lapsed', 'suspended', 'expired', 'withdrawn');  -- equal to internal/applications/domain (tested)

CREATE TABLE applications.applications (
  id              uuid PRIMARY KEY,
  tenant_id       uuid NOT NULL,
  environment     text NOT NULL CHECK (environment IN ('live', 'sandbox')),
  kind            applications.kind NOT NULL,
  country_code    char(2) NOT NULL,
  currency        char(3) NOT NULL,
  name            text CHECK (char_length(name) BETWEEN 1 AND 11),   -- a sender ID's proposed name
  preference      text CHECK (char_length(preference) <= 200),       -- a code: what the client would like
  purpose         text NOT NULL CHECK (char_length(purpose) BETWEEN 1 AND 1000),
  document_ids    uuid[] NOT NULL DEFAULT '{}',                       -- accounts' documents (task 2.8), checked at submission
  created_by      uuid NOT NULL,                                       -- user or API client
  submitted_at    timestamptz,
  created_at      timestamptz NOT NULL,
  updated_at      timestamptz NOT NULL,
  UNIQUE (id, tenant_id),
  CHECK ((kind = 'sender_id') = (name IS NOT NULL)),
  CHECK (kind <> 'sender_id' OR preference IS NULL)
);

CREATE TABLE applications.application_items (
  id                  uuid PRIMARY KEY,
  tenant_id           uuid NOT NULL,
  application_id      uuid NOT NULL,
  network             text NOT NULL CHECK (network ~ '^[A-Z][A-Z0-9_]{1,31}$'),
  state               applications.item_state NOT NULL DEFAULT 'draft',
  state_changed_at    timestamptz NOT NULL,
  chosen_option_id    uuid,
  label               text CHECK (char_length(label) BETWEEN 1 AND 64),   -- the name or code, once chosen
  mno_reference       text CHECK (char_length(mno_reference) <= 100),
  reason              text CHECK (char_length(reason) <= 500),             -- rejected, suspended, expired
  invoice_id          uuid,                                                 -- billing's one-off invoice
  payment_due_at      timestamptz,                                          -- from the invoice's delivery
  activated_at        timestamptz,
  operator_expires_on date,
  renewal_notified_at timestamptz,
  UNIQUE (id, tenant_id),
  UNIQUE (application_id, network),
  FOREIGN KEY (application_id, tenant_id) REFERENCES applications.applications (id, tenant_id),
  CHECK (state NOT IN ('applying', 'approved_awaiting_payment', 'active', 'suspended', 'expired')
         OR (chosen_option_id IS NOT NULL AND label IS NOT NULL)),
  CHECK (payment_due_at IS NULL OR invoice_id IS NOT NULL),
  CHECK ((activated_at IS NOT NULL) = (state IN ('active', 'suspended', 'expired')))
);

CREATE TABLE applications.mno_options (
  id                 uuid PRIMARY KEY,
  tenant_id          uuid NOT NULL,
  item_id            uuid NOT NULL,
  round              smallint NOT NULL CHECK (round >= 1),
  code               text NOT NULL CHECK (char_length(code) BETWEEN 1 AND 64),
  currency           char(3) NOT NULL,
  setup_fee_minor    bigint NOT NULL CHECK (setup_fee_minor >= 0),
  recurring_fee_minor bigint NOT NULL CHECK (recurring_fee_minor >= 0),
  interval           text NOT NULL CHECK (interval IN ('month', 'year')),
  prices_include_tax boolean NOT NULL,
  held_until         timestamptz,                                   -- the operator's hold, if it said
  status             text NOT NULL DEFAULT 'offered'
                     CHECK (status IN ('offered', 'chosen', 'superseded', 'released')),
  offered_by         uuid NOT NULL,                                 -- staff
  created_at         timestamptz NOT NULL,
  UNIQUE (id, tenant_id),
  UNIQUE (id, item_id),                                             -- for the item's chosen option
  UNIQUE (item_id, round, code),
  FOREIGN KEY (item_id, tenant_id) REFERENCES applications.application_items (id, tenant_id)
);
CREATE UNIQUE INDEX mno_options_one_chosen ON applications.mno_options (item_id) WHERE status = 'chosen';

-- An item's chosen option is one of its own.
ALTER TABLE applications.application_items ADD FOREIGN KEY (chosen_option_id, id)
  REFERENCES applications.mno_options (id, item_id);
CREATE INDEX application_items_by_application ON applications.application_items (application_id);
CREATE INDEX application_items_payment_due ON applications.application_items (payment_due_at)
  WHERE state = 'approved_awaiting_payment';
CREATE INDEX application_items_expiring ON applications.application_items (operator_expires_on)
  WHERE state IN ('active', 'suspended');

CREATE SEQUENCE applications.ticket_number_seq;

CREATE TABLE applications.ops_tickets (
  id              uuid PRIMARY KEY,
  tenant_id       uuid NOT NULL,
  application_id  uuid NOT NULL UNIQUE,
  number          bigint NOT NULL UNIQUE DEFAULT nextval('applications.ticket_number_seq')  -- APP-000123
                  CHECK (number >= 1),
  assignee_id     uuid,                                              -- staff
  opened_at       timestamptz NOT NULL,
  closed_at       timestamptz,                                       -- every item active or ended
  UNIQUE (id, tenant_id),
  FOREIGN KEY (application_id, tenant_id) REFERENCES applications.applications (id, tenant_id),
  CHECK (closed_at IS NULL OR closed_at >= opened_at)
);
CREATE INDEX ops_tickets_open ON applications.ops_tickets (opened_at) WHERE closed_at IS NULL;

CREATE TABLE applications.ticket_notes (                            -- insert-only
  id                uuid PRIMARY KEY,
  tenant_id         uuid NOT NULL,
  ticket_id         uuid NOT NULL,
  item_id           uuid,                                            -- a note about one network
  author_id         uuid NOT NULL,                                   -- staff
  body              text NOT NULL CHECK (char_length(body) BETWEEN 1 AND 4000),
  visible_to_client boolean NOT NULL DEFAULT false,
  created_at        timestamptz NOT NULL,
  FOREIGN KEY (ticket_id, tenant_id) REFERENCES applications.ops_tickets (id, tenant_id),
  FOREIGN KEY (item_id, tenant_id) REFERENCES applications.application_items (id, tenant_id)
);

CREATE TABLE applications.sla_timers (
  id           uuid PRIMARY KEY,
  tenant_id    uuid NOT NULL,
  item_id      uuid NOT NULL,
  phase        text NOT NULL CHECK (phase IN ('sourcing', 'applying')),
  started_at   timestamptz NOT NULL,
  warn_at      timestamptz NOT NULL,
  breach_at    timestamptz NOT NULL,
  warned_at    timestamptz,
  breached_at  timestamptz,
  stopped_at   timestamptz,
  FOREIGN KEY (item_id, tenant_id) REFERENCES applications.application_items (id, tenant_id),
  CHECK (started_at < warn_at AND warn_at < breach_at),
  CHECK (warned_at IS NULL OR warned_at >= warn_at),
  CHECK (breached_at IS NULL OR (breached_at >= breach_at AND warned_at IS NOT NULL)),
  CHECK (stopped_at IS NULL OR stopped_at >= started_at)
);
CREATE UNIQUE INDEX sla_timers_one_running ON applications.sla_timers (item_id, phase) WHERE stopped_at IS NULL;
CREATE INDEX sla_timers_due ON applications.sla_timers (warn_at) WHERE stopped_at IS NULL AND breached_at IS NULL;

CREATE TABLE applications.state_changes (                           -- insert-only; the item's history
  id          uuid PRIMARY KEY,
  tenant_id   uuid NOT NULL,
  item_id     uuid NOT NULL,
  from_state  applications.item_state NOT NULL,
  to_state    applications.item_state NOT NULL,
  event       text NOT NULL,
  actor       text NOT NULL CHECK (actor IN ('client', 'staff', 'system')),
  actor_id    uuid,                                                  -- the user, API client or staff member
  reason      text CHECK (char_length(reason) <= 500),
  at          timestamptz NOT NULL,                                  -- the app's clock
  recorded_at timestamptz NOT NULL DEFAULT now(),                    -- the transaction's: ties it to the state change
  UNIQUE (id, tenant_id),
  FOREIGN KEY (item_id, tenant_id) REFERENCES applications.application_items (id, tenant_id),
  CHECK (from_state <> to_state),
  CHECK (event ~ '^[a-z][a-z0-9_]{1,39}$'),
  CHECK ((actor = 'system') = (actor_id IS NULL))
);

CREATE TABLE applications.notifications (                            -- the dashboard's list and the email (task 10.6)
  id               uuid PRIMARY KEY,
  tenant_id        uuid NOT NULL,
  state_change_id  uuid NOT NULL UNIQUE,
  read_at          timestamptz,                                       -- per account, not per member
  email_status     text NOT NULL CHECK (email_status IN ('none', 'pending', 'sent', 'skipped', 'failed')),
  email_attempts   smallint NOT NULL DEFAULT 0 CHECK (email_attempts >= 0),
  email_next_at    timestamptz,                                       -- the next try, while pending
  emailed_at       timestamptz,
  created_at       timestamptz NOT NULL,
  FOREIGN KEY (state_change_id, tenant_id) REFERENCES applications.state_changes (id, tenant_id),
  CHECK ((email_status = 'pending') = (email_next_at IS NOT NULL)),
  CHECK ((email_status = 'sent') = (emailed_at IS NOT NULL)),
  CHECK (email_status <> 'none' OR email_attempts = 0)
);
CREATE INDEX notifications_by_tenant ON applications.notifications (tenant_id, created_at DESC, id DESC);
CREATE INDEX notifications_email_due ON applications.notifications (email_next_at) WHERE email_status = 'pending';

CREATE TABLE applications.ticket_checks (                            -- the ticket's document checklist (task 10.7b)
  id             uuid PRIMARY KEY,
  tenant_id      uuid NOT NULL,
  ticket_id      uuid NOT NULL,
  document_type  text NOT NULL CHECK (document_type ~ '^[a-z][a-z_]{1,39}$'),   -- one the pack requires for the kind
  verified       boolean NOT NULL,
  note           text CHECK (char_length(note) BETWEEN 1 AND 500),
  checked_by     uuid NOT NULL,                                       -- staff
  checked_at     timestamptz NOT NULL,
  UNIQUE (ticket_id, document_type),
  FOREIGN KEY (ticket_id, tenant_id) REFERENCES applications.ops_tickets (id, tenant_id),
  CHECK (verified OR note IS NOT NULL)                                -- not verified says why
);

CREATE TABLE applications.operator_batches (                         -- staff's filings with an operator (task 10.7b): VASPRO's, no tenant
  id                  uuid PRIMARY KEY,
  network             text NOT NULL CHECK (network ~ '^[A-Z][A-Z0-9_]{1,31}$'),
  kind                applications.kind NOT NULL,
  created_by          uuid NOT NULL,                                  -- staff
  created_at          timestamptz NOT NULL,
  results_applied_at  timestamptz                                     -- the operator's results, last applied
);

CREATE TABLE applications.operator_batch_items (
  batch_id   uuid NOT NULL REFERENCES applications.operator_batches (id),
  tenant_id  uuid NOT NULL,
  item_id    uuid NOT NULL UNIQUE,                                    -- a network is filed in one batch
  PRIMARY KEY (batch_id, item_id),
  FOREIGN KEY (item_id, tenant_id) REFERENCES applications.application_items (id, tenant_id)
);

CREATE TABLE applications.processed_events (       -- inbox: billing's events, each applied once
  event_id            uuid PRIMARY KEY,
  processed_at        timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE applications.outbox_events (
  id            uuid PRIMARY KEY,
  tenant_id     uuid,
  aggregate     text NOT NULL,
  aggregate_id  uuid NOT NULL,
  event_type    text NOT NULL,
  payload       jsonb NOT NULL,
  occurred_at   timestamptz NOT NULL DEFAULT now(),
  published_at  timestamptz
);
CREATE INDEX applications_outbox_unpublished ON applications.outbox_events (occurred_at) WHERE published_at IS NULL;

CREATE TABLE applications.idempotency_keys (
  tenant_id     uuid NOT NULL,
  key           text NOT NULL,
  request_hash  bytea NOT NULL,
  status_code   int,
  response      jsonb,
  created_at    timestamptz NOT NULL DEFAULT now(),
  expires_at    timestamptz NOT NULL,
  PRIMARY KEY (tenant_id, key)
);

-- Guards (data model §13, as tiers' in section 4). A new item starts in
-- draft. An item's state changes only with its state_changes row written
-- in the same transaction (recorded_at is the transaction's now()), from
-- and to matching, checked at commit so the two may come in either
-- order. Both bind every role, the owner included; a violation is
-- check_violation, as the CHECKs'.
-- +goose StatementBegin
CREATE FUNCTION applications.items_start_in_draft() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
  IF NEW.state <> 'draft' THEN
    RAISE EXCEPTION 'a new application item starts in draft, not %', NEW.state
      USING ERRCODE = 'check_violation';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER items_start_in_draft BEFORE INSERT ON applications.application_items
  FOR EACH ROW EXECUTE FUNCTION applications.items_start_in_draft();

-- It runs as the caller, in the caller's transaction, where RLS shows
-- the row it just wrote; a row RLS hides fails closed.
-- +goose StatementBegin
CREATE FUNCTION applications.item_state_recorded() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM applications.state_changes c
    WHERE c.item_id = NEW.id AND c.tenant_id = NEW.tenant_id
      AND c.from_state = OLD.state AND c.to_state = NEW.state
      AND c.recorded_at = now()) THEN
    RAISE EXCEPTION 'item % moved from % to % with no state change recorded in the same transaction', NEW.id, OLD.state, NEW.state
      USING ERRCODE = 'check_violation';
  END IF;
  RETURN NULL;
END $$;
-- +goose StatementEnd
REVOKE EXECUTE ON FUNCTION applications.item_state_recorded() FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION applications.items_start_in_draft() FROM PUBLIC;
CREATE CONSTRAINT TRIGGER item_state_recorded AFTER UPDATE OF state ON applications.application_items
  DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW WHEN (OLD.state IS DISTINCT FROM NEW.state)
  EXECUTE FUNCTION applications.item_state_recorded();

-- Roles (billing's pattern). applications_service holds the service's
-- privileges; its login role is granted it (with inheritance) and doesn't
-- own the tables, so these grants are a real limit. Updates are by
-- column: an application's tenant, kind, environment, country and
-- currency, an item's network, an option's price, a ticket's number, a
-- timer's times, history and notes are never rewritten, and nothing but
-- an idempotency key is ever deleted.
--
-- applications_system finds work across clients: staff's queue, the
-- sweeps (SLA timers, payment windows, renewals, the sandbox) and
-- billing's events. It only reads; the work happens in the client's own
-- transaction. It's NOLOGIN, granted WITH INHERIT FALSE so it applies
-- only inside db.Pool.WithRoleTx (1.8's lesson).
CREATE ROLE applications_service NOLOGIN;
CREATE ROLE applications_system NOLOGIN;
GRANT applications_system TO applications_service WITH INHERIT FALSE;
GRANT applications_system TO CURRENT_USER WITH INHERIT FALSE;

GRANT USAGE ON SCHEMA applications TO applications_service, applications_system;
GRANT SELECT ON ALL TABLES IN SCHEMA applications TO applications_service, applications_system;
GRANT INSERT ON ALL TABLES IN SCHEMA applications TO applications_service;
GRANT USAGE ON SEQUENCE applications.ticket_number_seq TO applications_service;

GRANT UPDATE (name, preference, purpose, document_ids, submitted_at, updated_at) ON applications.applications TO applications_service;
GRANT UPDATE (state, state_changed_at, chosen_option_id, label, mno_reference, reason, invoice_id, payment_due_at,
  activated_at, operator_expires_on, renewal_notified_at) ON applications.application_items TO applications_service;
GRANT UPDATE (status) ON applications.mno_options TO applications_service;
GRANT UPDATE (assignee_id, closed_at) ON applications.ops_tickets TO applications_service;
GRANT UPDATE (warned_at, breached_at, stopped_at) ON applications.sla_timers TO applications_service;
GRANT UPDATE (read_at, email_status, email_attempts, email_next_at, emailed_at) ON applications.notifications TO applications_service;
GRANT UPDATE (verified, note, checked_by, checked_at) ON applications.ticket_checks TO applications_service;
GRANT UPDATE (results_applied_at) ON applications.operator_batches TO applications_service;
GRANT UPDATE ON applications.outbox_events, applications.idempotency_keys TO applications_service;
GRANT DELETE ON applications.idempotency_keys TO applications_service;

-- Row-level security: the standard tenant policy on every client table
-- (data model §1), and applications_system's reads across clients.
-- processed_events, outbox_events and idempotency_keys are global, as in
-- the other schemas.

ALTER TABLE applications.applications ENABLE ROW LEVEL SECURITY;
ALTER TABLE applications.applications FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON applications.applications
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON applications.applications FOR SELECT TO applications_system USING (true);

ALTER TABLE applications.application_items ENABLE ROW LEVEL SECURITY;
ALTER TABLE applications.application_items FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON applications.application_items
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON applications.application_items FOR SELECT TO applications_system USING (true);

ALTER TABLE applications.mno_options ENABLE ROW LEVEL SECURITY;
ALTER TABLE applications.mno_options FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON applications.mno_options
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON applications.mno_options FOR SELECT TO applications_system USING (true);

ALTER TABLE applications.ops_tickets ENABLE ROW LEVEL SECURITY;
ALTER TABLE applications.ops_tickets FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON applications.ops_tickets
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON applications.ops_tickets FOR SELECT TO applications_system USING (true);

ALTER TABLE applications.ticket_notes ENABLE ROW LEVEL SECURITY;
ALTER TABLE applications.ticket_notes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON applications.ticket_notes
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON applications.ticket_notes FOR SELECT TO applications_system USING (true);

ALTER TABLE applications.sla_timers ENABLE ROW LEVEL SECURITY;
ALTER TABLE applications.sla_timers FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON applications.sla_timers
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON applications.sla_timers FOR SELECT TO applications_system USING (true);

ALTER TABLE applications.state_changes ENABLE ROW LEVEL SECURITY;
ALTER TABLE applications.state_changes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON applications.state_changes
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON applications.state_changes FOR SELECT TO applications_system USING (true);

ALTER TABLE applications.notifications ENABLE ROW LEVEL SECURITY;
ALTER TABLE applications.notifications FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON applications.notifications
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON applications.notifications FOR SELECT TO applications_system USING (true);

ALTER TABLE applications.ticket_checks ENABLE ROW LEVEL SECURITY;
ALTER TABLE applications.ticket_checks FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON applications.ticket_checks
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON applications.ticket_checks FOR SELECT TO applications_system USING (true);

-- A batch is VASPRO's (no tenant, no RLS, as processed_events); its
-- items are each a client's network, under the standard policy.
ALTER TABLE applications.operator_batch_items ENABLE ROW LEVEL SECURITY;
ALTER TABLE applications.operator_batch_items FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON applications.operator_batch_items
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON applications.operator_batch_items FOR SELECT TO applications_system USING (true);

-- +goose Down
DROP TABLE applications.idempotency_keys;
DROP TABLE applications.outbox_events;
DROP TABLE applications.processed_events;
DROP TABLE applications.operator_batch_items;
DROP TABLE applications.operator_batches;
DROP TABLE applications.ticket_checks;
DROP TABLE applications.notifications;
DROP TABLE applications.state_changes;
DROP TABLE applications.sla_timers;
DROP TABLE applications.ticket_notes;
DROP TABLE applications.ops_tickets;
DROP SEQUENCE applications.ticket_number_seq;
ALTER TABLE applications.application_items DROP COLUMN chosen_option_id;
DROP TABLE applications.mno_options;
DROP TABLE applications.application_items;
DROP TABLE applications.applications;
DROP TYPE applications.item_state;
DROP TYPE applications.kind;
DROP FUNCTION applications.item_state_recorded();
DROP FUNCTION applications.items_start_in_draft();
DROP SCHEMA applications;
DROP ROLE applications_system;
DROP ROLE applications_service;
