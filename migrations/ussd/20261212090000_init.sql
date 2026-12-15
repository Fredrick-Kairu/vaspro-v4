-- +goose Up
-- USSD (task 11.1): data model §14's tables, copied from the data model
-- by script, then the outbox, inbox and idempotency keys every schema
-- has, two guards on menu versions, the roles and grants, and row-level
-- security. Live sessions are in Redis, session events in ClickHouse.

CREATE SCHEMA ussd;
CREATE EXTENSION IF NOT EXISTS btree_gist;  -- the codes' exclusion; shared, never dropped by Down

CREATE TYPE ussd.code_kind AS ENUM ('ussd_code', 'ussd_shared_channel', 'ussd_extension_range');  -- billing's asset kinds
CREATE TYPE ussd.code_status AS ENUM ('reserved', 'active', 'suspended', 'released');
CREATE TYPE ussd.app_mode AS ENUM ('menu', 'external', 'callback');

CREATE TABLE ussd.apps (
  id                    uuid PRIMARY KEY,
  tenant_id             uuid NOT NULL,
  environment           text NOT NULL CHECK (environment IN ('live', 'sandbox')),
  name                  text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 100),
  mode                  ussd.app_mode NOT NULL,
  url                   text CHECK (char_length(url) BETWEEN 1 AND 2048),       -- external, callback: the client's URL
  failover_url          text CHECK (char_length(failover_url) BETWEEN 1 AND 2048),
  default_message       text NOT NULL CHECK (char_length(default_message) BETWEEN 1 AND 200),
  unavailable_message   text CHECK (char_length(unavailable_message) BETWEEN 1 AND 200),
  signing_secret_sealed bytea,                                                  -- menu (api_calls), callback: the HMAC key, KMS-sealed
  current_version_id    uuid,                                                   -- menu: the published version sessions start on
  created_at            timestamptz NOT NULL,
  updated_at            timestamptz NOT NULL,
  UNIQUE (id, tenant_id),
  UNIQUE (id, tenant_id, environment),                                       -- codes name an app of their own environment
  CHECK ((mode = 'menu') = (url IS NULL)),
  CHECK (failover_url IS NULL OR url IS NOT NULL),
  CHECK ((mode = 'external') = (signing_secret_sealed IS NULL)),
  CHECK (mode = 'menu' OR current_version_id IS NULL)
);

CREATE TABLE ussd.menu_versions (                                  -- a published version is never changed (a guard)
  id            uuid PRIMARY KEY,
  tenant_id     uuid NOT NULL,
  app_id        uuid NOT NULL,
  number        int NOT NULL CHECK (number >= 1),
  status        text NOT NULL CHECK (status IN ('draft', 'published')),
  nodes         jsonb NOT NULL CHECK (jsonb_typeof(nodes) = 'object'),     -- the node graph; the domain validates it
  created_at    timestamptz NOT NULL,
  published_at  timestamptz,
  UNIQUE (id, tenant_id),
  UNIQUE (app_id, number),
  FOREIGN KEY (app_id, tenant_id) REFERENCES ussd.apps (id, tenant_id),
  CHECK ((status = 'published') = (published_at IS NOT NULL))
);
CREATE UNIQUE INDEX menu_versions_one_draft ON ussd.menu_versions (app_id) WHERE status = 'draft';
ALTER TABLE ussd.apps ADD FOREIGN KEY (current_version_id, tenant_id) REFERENCES ussd.menu_versions (id, tenant_id);

CREATE TABLE ussd.codes (
  id              uuid PRIMARY KEY,
  tenant_id       uuid NOT NULL,
  environment     text NOT NULL CHECK (environment IN ('live', 'sandbox')),
  kind            ussd.code_kind NOT NULL,
  status          ussd.code_status NOT NULL,
  parent          text CHECK (parent ~ '^[0-9]{2,6}$'),                 -- shared: VASPRO's parent code, e.g. 309
  extension_from  int CHECK (extension_from BETWEEN 1 AND 9999),
  extension_to    int CHECK (extension_to BETWEEN 1 AND 9999),
  code            text CHECK (code ~ '^\*[0-9*]{2,30}#$'),             -- dedicated: as dialled, e.g. *483*55#
  network         text CHECK (network ~ '^[A-Z][A-Z0-9_]{1,31}$'),      -- dedicated: its operator
  source          text NOT NULL CHECK (source IN ('self_service', 'application_item', 'v3')),
  source_ref      text CHECK (char_length(source_ref) BETWEEN 1 AND 100),  -- the application item, or v3's code ID
  app_id          uuid,
  reason          text CHECK (char_length(reason) <= 500),             -- suspended or released
  allocated_at    timestamptz NOT NULL,
  released_at     timestamptz,
  UNIQUE (id, tenant_id),
  FOREIGN KEY (app_id, tenant_id, environment) REFERENCES ussd.apps (id, tenant_id, environment),  -- task 11.6: never another environment's app
  CHECK ((kind = 'ussd_code') = (code IS NOT NULL)),
  CHECK ((kind = 'ussd_code') = (network IS NOT NULL)),
  CHECK ((kind = 'ussd_code') = (parent IS NULL)),
  CHECK ((parent IS NULL) = (extension_from IS NULL) AND (parent IS NULL) = (extension_to IS NULL)),
  CHECK (kind <> 'ussd_shared_channel' OR extension_to = extension_from),
  CHECK (kind <> 'ussd_extension_range' OR extension_to > extension_from),
  CHECK ((status = 'released') = (released_at IS NOT NULL)),
  CHECK (source <> 'application_item' OR kind = 'ussd_code'),
  CHECK (source <> 'self_service' OR kind <> 'ussd_code'),
  CHECK ((source = 'self_service') = (source_ref IS NULL)),
  -- One live allocation per extension: no two channels or ranges overlap on a parent.
  EXCLUDE USING gist (environment WITH =, parent WITH =, int4range(extension_from, extension_to, '[]') WITH &&)
    WHERE (status <> 'released' AND parent IS NOT NULL)
);
CREATE UNIQUE INDEX codes_one_live_dedicated ON ussd.codes (environment, code, network) WHERE status <> 'released' AND code IS NOT NULL;
CREATE UNIQUE INDEX codes_source ON ussd.codes (source, source_ref) WHERE source_ref IS NOT NULL;

CREATE TABLE ussd.daily_sessions (                                 -- per tenant, day (the country's zone) and network
  tenant_id     uuid NOT NULL,
  environment   text NOT NULL CHECK (environment IN ('live', 'sandbox')),
  day           date NOT NULL,
  network       text NOT NULL CHECK (network ~ '^[A-Z][A-Z0-9_]{1,31}$'),
  sessions      int NOT NULL CHECK (sessions >= 0),
  tokens        numeric(18,6) NOT NULL CHECK (tokens >= 0),
  PRIMARY KEY (tenant_id, environment, day, network)
);

CREATE TABLE ussd.low_balance_levels (                             -- the level set in the ledger, once per tenant per day (task 11.7)
  tenant_id       uuid NOT NULL,
  day             date NOT NULL,                                      -- the country's
  level_tokens    numeric(18,6) NOT NULL CHECK (level_tokens >= 0),   -- 0: no use in the window, no level
  kept            boolean NOT NULL,                                   -- a client's own level stayed
  set_at          timestamptz NOT NULL,
  PRIMARY KEY (tenant_id, day)
);

CREATE TABLE ussd.processed_events (       -- inbox: billing's and applications' events, each applied once
  event_id            uuid PRIMARY KEY,
  processed_at        timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE ussd.outbox_events (
  id            uuid PRIMARY KEY,
  tenant_id     uuid,
  aggregate     text NOT NULL,
  aggregate_id  uuid NOT NULL,
  event_type    text NOT NULL,
  payload       jsonb NOT NULL,
  occurred_at   timestamptz NOT NULL DEFAULT now(),
  published_at  timestamptz
);
CREATE INDEX ussd_outbox_unpublished ON ussd.outbox_events (occurred_at) WHERE published_at IS NULL;

CREATE TABLE ussd.idempotency_keys (
  tenant_id     uuid NOT NULL,
  key           text NOT NULL,
  request_hash  bytea NOT NULL,
  status_code   int,
  response      jsonb,
  created_at    timestamptz NOT NULL DEFAULT now(),
  expires_at    timestamptz NOT NULL,
  PRIMARY KEY (tenant_id, key)
);

-- Guards (data model §14). A published version is never changed: only a
-- draft is updated, and publishing sets its status and time together
-- (the CHECK). An app's current version is one of its own published
-- versions. Both bind every role, the owner included; a violation is
-- check_violation, as the CHECKs'. They run as the caller, where RLS
-- shows the caller's own rows; a row RLS hides fails closed.
-- +goose StatementBegin
CREATE FUNCTION ussd.published_versions_are_final() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
  IF OLD.status = 'published' THEN
    RAISE EXCEPTION 'menu version % is published and can''t change', OLD.id
      USING ERRCODE = 'check_violation';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER published_versions_are_final BEFORE UPDATE ON ussd.menu_versions
  FOR EACH ROW EXECUTE FUNCTION ussd.published_versions_are_final();

-- +goose StatementBegin
CREATE FUNCTION ussd.current_version_is_published() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
  IF NEW.current_version_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM ussd.menu_versions v
    WHERE v.id = NEW.current_version_id AND v.tenant_id = NEW.tenant_id
      AND v.app_id = NEW.id AND v.status = 'published') THEN
    RAISE EXCEPTION 'app %''s current version % isn''t one of its published versions', NEW.id, NEW.current_version_id
      USING ERRCODE = 'check_violation';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER current_version_is_published BEFORE INSERT OR UPDATE OF current_version_id ON ussd.apps
  FOR EACH ROW EXECUTE FUNCTION ussd.current_version_is_published();
REVOKE EXECUTE ON FUNCTION ussd.published_versions_are_final() FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION ussd.current_version_is_published() FROM PUBLIC;

-- Roles (applications' pattern). ussd_service holds the service's
-- privileges; its login role is granted it (with inheritance) and doesn't
-- own the tables, so these grants are a real limit. Updates are by
-- column: an app's tenant and environment, a version's app and number, a
-- code's tenant, kind, place and source, a day's network and a notice
-- are never rewritten, and nothing but an idempotency key is deleted.
--
-- ussd_system reads across clients: a session's start finds the dialled
-- code's tenant and app, the pool lists the free channels, and the
-- sweeps (low balance) and billing's and applications' events find their
-- work. It only reads; the work happens in the client's own transaction.
-- NOLOGIN, granted WITH INHERIT FALSE so it applies only inside
-- db.Pool.WithRoleTx.
CREATE ROLE ussd_service NOLOGIN;
CREATE ROLE ussd_system NOLOGIN;
GRANT ussd_system TO ussd_service WITH INHERIT FALSE;
GRANT ussd_system TO CURRENT_USER WITH INHERIT FALSE;

GRANT USAGE ON SCHEMA ussd TO ussd_service, ussd_system;
GRANT SELECT ON ALL TABLES IN SCHEMA ussd TO ussd_service, ussd_system;
GRANT INSERT ON ALL TABLES IN SCHEMA ussd TO ussd_service;

GRANT UPDATE (name, mode, url, failover_url, default_message, unavailable_message, signing_secret_sealed,
  current_version_id, updated_at) ON ussd.apps TO ussd_service;
GRANT UPDATE (nodes, status, published_at) ON ussd.menu_versions TO ussd_service;
GRANT UPDATE (status, app_id, reason, released_at) ON ussd.codes TO ussd_service;
GRANT UPDATE (sessions, tokens) ON ussd.daily_sessions TO ussd_service;
GRANT UPDATE ON ussd.outbox_events, ussd.idempotency_keys TO ussd_service;
GRANT DELETE ON ussd.idempotency_keys TO ussd_service;

-- Row-level security: the standard tenant policy on every client table
-- (data model §1), and ussd_system's reads across clients.
-- processed_events, outbox_events and idempotency_keys are global, as in
-- the other schemas.

ALTER TABLE ussd.apps ENABLE ROW LEVEL SECURITY;
ALTER TABLE ussd.apps FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ussd.apps
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON ussd.apps FOR SELECT TO ussd_system USING (true);

ALTER TABLE ussd.menu_versions ENABLE ROW LEVEL SECURITY;
ALTER TABLE ussd.menu_versions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ussd.menu_versions
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON ussd.menu_versions FOR SELECT TO ussd_system USING (true);

ALTER TABLE ussd.codes ENABLE ROW LEVEL SECURITY;
ALTER TABLE ussd.codes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ussd.codes
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON ussd.codes FOR SELECT TO ussd_system USING (true);

ALTER TABLE ussd.daily_sessions ENABLE ROW LEVEL SECURITY;
ALTER TABLE ussd.daily_sessions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ussd.daily_sessions
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON ussd.daily_sessions FOR SELECT TO ussd_system USING (true);

ALTER TABLE ussd.low_balance_levels ENABLE ROW LEVEL SECURITY;
ALTER TABLE ussd.low_balance_levels FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON ussd.low_balance_levels
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON ussd.low_balance_levels FOR SELECT TO ussd_system USING (true);

-- +goose Down
DROP SCHEMA ussd CASCADE;
REVOKE ussd_system FROM CURRENT_USER;
DROP ROLE ussd_system;
DROP ROLE ussd_service;
