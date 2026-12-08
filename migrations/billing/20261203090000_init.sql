-- +goose Up
-- Billing (task 9.1): data model §6's tables, copied from the data model
-- by script with OQ-45's and OQ-47's additions, then the outbox and idempotency keys
-- every schema has, two triggers that keep an issued invoice as issued,
-- the roles and grants, and row-level security.
--
-- billing_email is citext. The extension is database-wide, so it's
-- created if missing and never dropped by Down (as contacts does).
CREATE EXTENSION IF NOT EXISTS citext;
-- invoice_lines_once's and plans' EXCLUDEs need btree_gist for its equality columns (as the ledger's).
CREATE EXTENSION IF NOT EXISTS btree_gist;


CREATE SCHEMA billing;

CREATE TABLE billing.billing_profiles (          -- one per client account
  tenant_id           uuid PRIMARY KEY,
  currency            char(3) NOT NULL,
  country_code        char(2) NOT NULL,        -- decides tax, eTIMS and the number series
  billing_day         smallint NOT NULL DEFAULT 1 CHECK (billing_day BETWEEN 1 AND 28),
  mode                text NOT NULL DEFAULT 'prepaid' CHECK (mode IN ('prepaid', 'postpaid')),
  credit_limit_minor  bigint NOT NULL DEFAULT 0,   -- postpaid only
  payment_terms_days  smallint NOT NULL DEFAULT 7,
  timezone            text NOT NULL,           -- Addition (OQ-45): the client's zone, for usage months and cycles
  auto_pay            boolean NOT NULL DEFAULT false,
  auto_pay_sources    text[] NOT NULL DEFAULT '{main_wallet}',  -- tried in order: main_wallet, card (OQ-45: no standing order)
  auto_pay_card_id    uuid,                    -- Addition (OQ-45): payments.card_payment_methods, when card is a source
  billing_email       citext NOT NULL,
  billing_name        text NOT NULL,
  tax_pin             text,                    -- KRA PIN in Kenya, TIN elsewhere
  postal_address      text,
  version             bigint NOT NULL DEFAULT 0,
  updated_at          timestamptz NOT NULL DEFAULT now(),
  -- Additions (OQ-45):
  CHECK (auto_pay_sources <@ ARRAY['main_wallet', 'card'] AND cardinality(auto_pay_sources) >= 1),
  CHECK (('card' = ANY (auto_pay_sources)) = (auto_pay_card_id IS NOT NULL))
);

CREATE TABLE billing.plans (                     -- global catalogue: bundles and support plans
  id                  uuid PRIMARY KEY,
  code                text NOT NULL,
  name                text NOT NULL,
  country_code        char(2) NOT NULL,
  currency            char(3) NOT NULL,
  interval            text NOT NULL CHECK (interval IN ('month', 'year')),
  price_minor         bigint NOT NULL CHECK (price_minor >= 0),
  prices_include_tax  boolean NOT NULL,
  includes            jsonb NOT NULL DEFAULT '{}',   -- e.g. {"sms_tokens": 5000}
  effective_from      timestamptz NOT NULL,
  effective_to        timestamptz,
  -- Additions (OQ-49): maker-checker, as token prices (§5). A pending version is never sold.
  status              text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'active', 'rejected')),
  created_by          uuid NOT NULL,
  decided_by          uuid,
  decided_at          timestamptz,
  created_at          timestamptz NOT NULL DEFAULT now(),
  UNIQUE (code, country_code, effective_from),
  CHECK ((status = 'pending') = (decided_by IS NULL)),
  CHECK ((decided_by IS NULL) = (decided_at IS NULL)),
  CHECK (decided_by IS NULL OR decided_by <> created_by),
  CHECK (effective_to IS NULL OR effective_to > effective_from),
  -- two active versions of one plan never overlap
  EXCLUDE USING gist (code WITH =, country_code WITH =, tstzrange(effective_from, effective_to) WITH &&)
    WHERE (status = 'active')
);

CREATE TABLE billing.subscriptions (             -- plans and recurring top-ups a client signed up for
  id                  uuid PRIMARY KEY,
  tenant_id           uuid NOT NULL,
  kind                text NOT NULL CHECK (kind IN ('plan', 'recurring_topup')),
  plan_id             uuid REFERENCES billing.plans (id),
  topup_minor         bigint,
  status              text NOT NULL CHECK (status IN ('active', 'paused', 'cancelled')),
  started_on          date NOT NULL,
  next_bill_on        date NOT NULL,
  cancelled_at        timestamptz,
  created_by          uuid NOT NULL,
  CHECK (kind <> 'plan' OR plan_id IS NOT NULL),
  CHECK (kind <> 'recurring_topup' OR topup_minor > 0),
  -- Additions (OQ-45): exactly one of plan and amount; cancelled exactly when cancelled_at is set.
  CHECK ((plan_id IS NULL) <> (topup_minor IS NULL)),
  CHECK ((status = 'cancelled') = (cancelled_at IS NOT NULL))
);
CREATE INDEX subscriptions_due ON billing.subscriptions (next_bill_on) WHERE status = 'active';

CREATE TYPE billing.asset_kind AS ENUM (
  'ussd_code', 'ussd_shared_channel', 'ussd_extension_range', 'shortcode', 'sender_id');

CREATE TABLE billing.billable_assets (           -- the register the billing run reads
  id                  uuid PRIMARY KEY,
  tenant_id           uuid NOT NULL,
  kind                billing.asset_kind NOT NULL,
  label               text NOT NULL,           -- '*384*12#', '22384', 'ACME'
  country_code        char(2) NOT NULL,
  operator_code       text,                    -- null where one fee covers every network
  source_type         text NOT NULL,           -- billable_asset.activated's asset_type: application, ussd_code ...
  source_id           uuid NOT NULL,           -- the record in Applications or USSD
  revenue_code        text NOT NULL CHECK (revenue_code IN ('ussd', 'shortcode', 'sender_id')),  -- Addition (OQ-45)
  fee_minor           bigint NOT NULL CHECK (fee_minor >= 0),
  currency            char(3) NOT NULL,
  prices_include_tax  boolean NOT NULL,
  interval            text NOT NULL DEFAULT 'month' CHECK (interval IN ('month', 'year')),
  status              text NOT NULL CHECK (status IN ('active', 'suspended', 'released')),
  billing_starts_on   date NOT NULL,           -- the day it went live after payment
  next_bill_on        date NOT NULL,
  suspended_at        timestamptz,
  released_on         date,
  suspension_due_at   timestamptz,             -- Addition (OQ-45): in staff's due-for-suspension queue since
  suspension_invoice_id uuid,                  -- Addition (OQ-45): the unpaid invoice that put it there
  version             bigint NOT NULL DEFAULT 0,
  UNIQUE (source_type, source_id),
  -- Additions (OQ-45; task 9.8): queued only while active; the invoice
  -- is named exactly while the asset is queued or suspended for it.
  CHECK (suspension_due_at IS NULL OR status = 'active'),
  CHECK ((suspension_invoice_id IS NULL) = (suspension_due_at IS NULL AND status <> 'suspended')),
  CHECK ((status = 'suspended') = (suspended_at IS NOT NULL)),
  CHECK ((status = 'released') = (released_on IS NOT NULL))
);
CREATE INDEX billable_assets_due ON billing.billable_assets (next_bill_on) WHERE status <> 'released';
CREATE INDEX billable_assets_suspension_queue ON billing.billable_assets (suspension_due_at)   -- task 9.8: staff's queue
  WHERE suspension_due_at IS NOT NULL;
CREATE INDEX billable_assets_held ON billing.billable_assets (suspension_invoice_id)        -- task 9.8: reactivation on payment
  WHERE suspension_invoice_id IS NOT NULL;

CREATE TABLE billing.usage_accruals (            -- running monthly totals from ledger usage.posted events
  tenant_id           uuid NOT NULL,
  period_month        date NOT NULL,           -- first day of the month, in the client's time zone
  service_code        text NOT NULL,
  currency            char(3) NOT NULL,
  tokens              numeric(18,6) NOT NULL DEFAULT 0,
  net_minor           bigint NOT NULL DEFAULT 0,
  tax_minor           bigint NOT NULL DEFAULT 0,
  batches             int NOT NULL DEFAULT 0,
  -- Additions (task 9.5): billable events, and the VAT a VAT-exclusive settlement
  -- left in the receivable, which makes the usage invoice partially paid.
  events              bigint NOT NULL DEFAULT 0,
  receivable_minor    bigint NOT NULL DEFAULT 0,
  PRIMARY KEY (tenant_id, period_month, service_code, currency),
  CHECK (tokens >= 0 AND net_minor >= 0 AND tax_minor >= 0 AND batches >= 0 AND events >= 0),
  CHECK (receivable_minor BETWEEN 0 AND tax_minor),
  CHECK (period_month = date_trunc('month', period_month)::date)
);

CREATE TABLE billing.number_series (             -- gapless numbers per country and document type
  country_code        char(2) NOT NULL,
  doc_type            text NOT NULL CHECK (doc_type IN ('invoice', 'credit_note', 'topup_request')),  -- OQ-48: topup_request
  prefix              text NOT NULL,           -- e.g. 'VKE-INV-'
  next_value          bigint NOT NULL CHECK (next_value >= 1),   -- OQ-45: CHECK added
  PRIMARY KEY (country_code, doc_type),
  CHECK (prefix ~ '^[A-Z0-9-]{1,16}$')                           -- Addition (OQ-45): as the pack's
);
-- Locked with SELECT ... FOR UPDATE in the transaction that issues the document, so a rollback leaves no gap.

CREATE TYPE billing.invoice_kind AS ENUM ('recurring', 'usage', 'one_off', 'topup_request');
CREATE TYPE billing.invoice_status AS ENUM (
  'draft', 'issued', 'partially_paid', 'paid', 'overdue', 'void');

CREATE TABLE billing.invoices (
  id                  uuid PRIMARY KEY,
  tenant_id           uuid NOT NULL,
  number              text UNIQUE,             -- set at issue; drafts have none
  kind                billing.invoice_kind NOT NULL,
  status              billing.invoice_status NOT NULL DEFAULT 'draft',
  source_key          text NOT NULL,           -- e.g. 'recurring:2026-11', 'usage:2026-10'
  country_code        char(2) NOT NULL,
  currency            char(3) NOT NULL,
  period_start        date,
  period_end          date,
  subtotal_minor      bigint NOT NULL DEFAULT 0,
  tax_minor           bigint NOT NULL DEFAULT 0,
  total_minor         bigint NOT NULL DEFAULT 0,
  paid_minor          bigint NOT NULL DEFAULT 0,
  credited_minor      bigint NOT NULL DEFAULT 0,
  bill_to             jsonb NOT NULL,          -- name, address and tax PIN as they were at issue
  issued_at           timestamptz,
  due_at              timestamptz,
  paid_at             timestamptz,
  voided_at           timestamptz,
  void_reason         text,
  ledger_transaction_id uuid,                  -- the receivable posting, where there is one
  pdf_object_key      text,
  etims_status        text CHECK (etims_status IN ('not_required', 'pending', 'accepted', 'failed')),
  etims_number        text,                    -- the number KRA's control unit returns
  -- Additions (OQ-45):
  etims_signature     text,                    -- the control unit's signature, printed with its QR code
  etims_next_attempt_at timestamptz,           -- the next submission while pending
  -- Task 9.10a: the invoice number on VASPRO's eTIMS device (one sequence for invoices and credit notes),
  -- KRA's receipt (number, signature, internal data, control unit IDs, time), and the first attempt.
  etims_invoice_no    bigint,
  etims_receipt       jsonb,
  etims_first_attempt_at timestamptz,
  void_transaction_id uuid,                    -- the posting that reverses the issue, when voided
  voided_by           uuid,                    -- task 9.6: the staff member who voided it
  auto_pay_attempted_at timestamptz,          -- task 9.7: auto-pay tries once, paid or refused for funds
  delivered_at        timestamptz,             -- emailed with its PDF, only once eTIMS accepts it (or isn't needed)
  pre_v4              boolean NOT NULL DEFAULT false,  -- imported from v3 (no tax lines)
  created_at          timestamptz NOT NULL DEFAULT now(),
  version             bigint NOT NULL DEFAULT 0,
  UNIQUE (tenant_id, source_key),              -- one invoice per client per cycle, even if the run repeats
  CHECK (paid_minor + credited_minor <= total_minor),
  -- Additions (OQ-45):
  UNIQUE (id, tenant_id),                      -- children reference (id, tenant_id), as in webhooks (§9)
  CHECK ((status = 'draft') = (number IS NULL)),
  CHECK ((status = 'draft') = (issued_at IS NULL)),
  CHECK (status = 'draft' OR etims_status IS NOT NULL),
  CHECK ((status = 'void') = (voided_at IS NOT NULL AND void_reason IS NOT NULL)),
  CHECK ((status = 'void') = (voided_by IS NOT NULL)),  -- task 9.6
  CHECK (void_transaction_id IS NULL OR (status = 'void' AND ledger_transaction_id IS NOT NULL)),  -- task 9.6: the void reverses a posted issue
  CHECK (status <> 'void' OR paid_minor = 0),  -- voided only while nothing is paid
  CHECK (delivered_at IS NULL OR etims_status IN ('not_required', 'accepted')),
  CHECK ((due_at IS NULL) = (delivered_at IS NULL) OR pre_v4),  -- due from delivery, never before
  CHECK (subtotal_minor >= 0 AND tax_minor >= 0 AND total_minor = subtotal_minor + tax_minor),
  CHECK (paid_minor >= 0 AND credited_minor >= 0),
  -- Task 9.10a: accepted means KRA's number, signature and receipt are kept.
  CHECK (etims_status IS DISTINCT FROM 'accepted' OR (etims_number IS NOT NULL AND etims_signature IS NOT NULL
    AND etims_receipt IS NOT NULL AND etims_invoice_no IS NOT NULL)),
  UNIQUE (country_code, etims_invoice_no)
);
CREATE INDEX invoices_tenant ON billing.invoices (tenant_id, issued_at DESC);
CREATE INDEX invoices_open ON billing.invoices (due_at) WHERE status IN ('issued', 'partially_paid', 'overdue');
CREATE INDEX invoices_etims_due ON billing.invoices (etims_next_attempt_at) WHERE etims_status = 'pending';   -- task 9.10a
CREATE INDEX invoices_to_deliver ON billing.invoices (issued_at)                                                   -- task 9.10b
  WHERE delivered_at IS NULL AND status IN ('issued', 'partially_paid', 'paid', 'overdue') AND etims_status IN ('accepted', 'not_required');
CREATE INDEX invoices_to_post ON billing.invoices (issued_at)   -- task 9.6: the posting sweeper's work
  WHERE kind = 'recurring' AND status <> 'draft'
    AND (ledger_transaction_id IS NULL OR (status = 'void' AND void_transaction_id IS NULL));

CREATE TABLE billing.invoice_lines (
  id                  uuid PRIMARY KEY,
  invoice_id          uuid NOT NULL,
  tenant_id           uuid NOT NULL,
  FOREIGN KEY (invoice_id, tenant_id) REFERENCES billing.invoices (id, tenant_id),  -- OQ-45: was invoice_id alone
  line_no             smallint NOT NULL,
  item_type           text NOT NULL CHECK (item_type IN ('asset', 'subscription', 'usage', 'one_off', 'topup')),
  item_id             uuid,                    -- billable_assets or subscriptions; null for one-off lines
  description         text NOT NULL,
  quantity            numeric(18,6) NOT NULL DEFAULT 1,
  unit_price_minor    bigint NOT NULL,
  proration           numeric(8,6) NOT NULL DEFAULT 1,   -- share of the period charged, e.g. 0.533333
  net_minor           bigint NOT NULL,
  tax_code            text,                    -- null on top-up lines
  tax_rate            numeric(6,4),
  tax_minor           bigint NOT NULL DEFAULT 0,
  service_period      daterange,
  revenue_code        text,                    -- Addition (OQ-45): the ledger's revenue service code and the
                                               -- pack's item code key (sms, sender_id, ussd, shortcode, plan); null on top-up lines
  UNIQUE (invoice_id, line_no),
  UNIQUE (id, tenant_id),                                  -- task 9.9: credit note lines reference (id, tenant_id)
  CHECK ((item_type = 'topup') = (revenue_code IS NULL)),  -- Addition (OQ-45)
  CHECK ((item_type = 'topup') = (tax_code IS NULL))       -- Addition (OQ-45): no VAT on a top-up request
);
-- OQ-47: an exclusion constraint rather than a unique index, so an asset, plan or top-up is never billed
-- twice for any day, even when a billing-day change moves its period boundaries. Needs btree_gist.
ALTER TABLE billing.invoice_lines ADD CONSTRAINT invoice_lines_once
  EXCLUDE USING gist (item_type WITH =, item_id WITH =, service_period WITH &&)
  WHERE (item_type IN ('asset', 'subscription', 'topup'));   -- a top-up line's item is its subscription

CREATE TABLE billing.invoice_payments (          -- how each invoice was paid, in part or in full
  id                  uuid PRIMARY KEY,
  invoice_id          uuid NOT NULL,
  tenant_id           uuid NOT NULL,
  source              text NOT NULL CHECK (source IN ('auto_pay_wallet', 'auto_pay_card',
                        'pay_now', 'wallet', 'manual')),  -- OQ-45: no standing order
  amount_minor        bigint NOT NULL CHECK (amount_minor > 0),
  payment_intent_id   uuid,                    -- Payments, for Pay now and card
  ledger_transaction_id uuid NOT NULL UNIQUE,  -- OQ-45: UNIQUE, so a repeated payment event applies once
  paid_at             timestamptz NOT NULL,
  created_by          uuid,
  FOREIGN KEY (invoice_id, tenant_id) REFERENCES billing.invoices (id, tenant_id),
  CHECK ((source IN ('pay_now', 'auto_pay_card')) = (payment_intent_id IS NOT NULL))  -- Addition (OQ-45)
);

CREATE TABLE billing.credit_notes (
  id                  uuid PRIMARY KEY,
  tenant_id           uuid NOT NULL,
  invoice_id          uuid NOT NULL,
  number              text UNIQUE,
  reason              text NOT NULL,
  net_minor           bigint NOT NULL CHECK (net_minor > 0),
  tax_minor           bigint NOT NULL DEFAULT 0 CHECK (tax_minor >= 0),
  reversal_id         uuid,                    -- ledger.reversals, when money goes back
  -- OQ-45: maker-checker statuses (was draft and issued)
  status              text NOT NULL CHECK (status IN ('pending_approval', 'issued', 'rejected')),
  etims_status        text CHECK (etims_status IN ('not_required', 'pending', 'accepted', 'failed')),
  etims_number        text,
  created_by          uuid NOT NULL,
  approved_by         uuid,
  issued_at           timestamptz,
  -- Additions (OQ-45):
  receivable_minor    bigint NOT NULL DEFAULT 0 CHECK (receivable_minor >= 0),    -- credited against the unpaid part
  wallet_credit_minor bigint NOT NULL DEFAULT 0 CHECK (wallet_credit_minor >= 0), -- the part already paid, back to the main wallet
  ledger_transaction_id uuid,
  rejected_by         uuid,
  rejection_reason    text,
  decided_at          timestamptz,
  etims_signature     text,
  etims_next_attempt_at timestamptz,
  etims_invoice_no    bigint,                  -- task 9.10a, as on invoices
  etims_receipt       jsonb,
  etims_first_attempt_at timestamptz,
  pdf_object_key      text,                    -- task 9.10b: its PDF, sealed, kept with no expiry
  delivered_at        timestamptz,
  created_at          timestamptz NOT NULL DEFAULT now(),
  version             bigint NOT NULL DEFAULT 0,
  FOREIGN KEY (invoice_id, tenant_id) REFERENCES billing.invoices (id, tenant_id),
  CHECK (approved_by IS NULL OR approved_by <> created_by),
  CHECK (rejected_by IS NULL OR rejected_by <> created_by),
  CHECK (receivable_minor + wallet_credit_minor = net_minor + tax_minor),
  CHECK ((status = 'issued') = (approved_by IS NOT NULL AND number IS NOT NULL AND issued_at IS NOT NULL
                                AND etims_status IS NOT NULL)),
  CHECK ((status = 'rejected') = (rejected_by IS NOT NULL AND rejection_reason IS NOT NULL)),
  CHECK ((status = 'pending_approval') = (decided_at IS NULL)),
  CHECK (delivered_at IS NULL OR etims_status IN ('not_required', 'accepted')),
  UNIQUE (id, tenant_id),                      -- task 9.9: its lines reference (id, tenant_id)
  CHECK (ledger_transaction_id IS NULL OR status = 'issued'),                      -- task 9.9: posted once issued
  CHECK (etims_status IS DISTINCT FROM 'accepted' OR (etims_number IS NOT NULL AND etims_signature IS NOT NULL
    AND etims_receipt IS NOT NULL AND etims_invoice_no IS NOT NULL))               -- task 9.10a
);
CREATE INDEX credit_notes_pending ON billing.credit_notes (created_at) WHERE status = 'pending_approval';  -- task 9.9: staff's queue
CREATE INDEX credit_notes_etims_due ON billing.credit_notes (etims_next_attempt_at) WHERE etims_status = 'pending';  -- task 9.10a

-- Task 9.9: what a credit note credits, line by line (eTIMS reports it by
-- item). Never rewritten; the app keeps each line to one of the credit
-- note's own invoice and to what's left of it.
CREATE TABLE billing.credit_note_lines (
  id                  uuid PRIMARY KEY,
  credit_note_id      uuid NOT NULL,
  tenant_id           uuid NOT NULL,
  invoice_line_id     uuid NOT NULL,
  net_minor           bigint NOT NULL CHECK (net_minor > 0),
  tax_minor           bigint NOT NULL DEFAULT 0 CHECK (tax_minor >= 0),
  FOREIGN KEY (credit_note_id, tenant_id) REFERENCES billing.credit_notes (id, tenant_id),
  FOREIGN KEY (invoice_line_id, tenant_id) REFERENCES billing.invoice_lines (id, tenant_id),
  UNIQUE (credit_note_id, invoice_line_id)
);
CREATE INDEX credit_note_lines_invoice_line ON billing.credit_note_lines (invoice_line_id);

CREATE TABLE billing.pay_links (                 -- the signed Pay now link in invoice emails
  id                  uuid PRIMARY KEY,
  invoice_id          uuid NOT NULL,
  tenant_id           uuid NOT NULL,
  FOREIGN KEY (invoice_id, tenant_id) REFERENCES billing.invoices (id, tenant_id),  -- OQ-45
  token_hash          bytea NOT NULL UNIQUE,   -- the link carries the token; only its hash is kept
  status              text NOT NULL CHECK (status IN ('active', 'used', 'revoked', 'expired')),
  expires_at          timestamptz NOT NULL,
  last_opened_at      timestamptz,
  created_at          timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX pay_links_one_active ON billing.pay_links (invoice_id) WHERE status = 'active';  -- task 9.7-2: a new link revokes the old

CREATE TABLE billing.dunning_steps (
  id                  uuid PRIMARY KEY,
  invoice_id          uuid NOT NULL,
  tenant_id           uuid NOT NULL,
  step                text NOT NULL CHECK (step IN ('reminder_before', 'due', 'overdue', 'reminder_after',
                        'final_notice', 'suspend_assets')),        -- task 9.8: overdue, the status change
  scheduled_for       timestamptz NOT NULL,
  done_at             timestamptz,
  -- OQ-45: queued_for_staff when the pack doesn't suspend automatically. Task 9.8:
  -- superseded (a later reminder was due too, so only it was sent), no_assets (nothing to
  -- suspend), skipped_void.
  outcome             text CHECK (outcome IN ('sent', 'skipped_paid', 'skipped_void', 'superseded', 'queued_for_staff',
                        'suspended', 'no_assets', 'failed')),
  UNIQUE (invoice_id, step),
  FOREIGN KEY (invoice_id, tenant_id) REFERENCES billing.invoices (id, tenant_id),  -- OQ-45
  CHECK ((done_at IS NULL) = (outcome IS NULL)),                                   -- OQ-45
  CHECK (outcome NOT IN ('queued_for_staff', 'suspended', 'no_assets') OR step = 'suspend_assets')  -- task 9.8
);
CREATE INDEX dunning_due ON billing.dunning_steps (scheduled_for) WHERE done_at IS NULL;

CREATE TABLE billing.etims_submissions (         -- Kenya: each invoice and credit note sent to KRA
  id                  uuid PRIMARY KEY,
  tenant_id           uuid NOT NULL,
  document_type       text NOT NULL CHECK (document_type IN ('invoice', 'credit_note')),
  document_id         uuid NOT NULL,
  attempt             smallint NOT NULL,
  request             jsonb NOT NULL,
  response            jsonb,
  outcome             text NOT NULL CHECK (outcome IN ('pending', 'accepted', 'rejected', 'error')),
  submitted_at        timestamptz NOT NULL DEFAULT now(),
  UNIQUE (document_type, document_id, attempt)
);

-- Task 9.10a: VASPRO's eTIMS device (KRA's online sales control unit,
-- OSCU) per country, initialised by the ops CLI; KRA's communication key
-- sealed with Envelope. Its invoice numbers are one gapless sequence
-- across invoices and credit notes, taken under the row's lock.
CREATE TABLE billing.etims_devices (
  country_code        char(2) PRIMARY KEY,
  tin                 text NOT NULL CHECK (tin ~ '^[A-Z][0-9]{9}[A-Z]$'),   -- VASPRO's KRA PIN
  branch_id           text NOT NULL CHECK (branch_id ~ '^[0-9]{2}$'),
  device_serial       text NOT NULL CHECK (length(device_serial) BETWEEN 1 AND 100),
  cmc_key_ciphertext  bytea NOT NULL,          -- KRA's communication key, sealed; never logged or returned
  kms_key_id          text NOT NULL,
  sdc_id              text,                    -- the control unit KRA assigned
  mrc_no              text,
  next_invoice_no     bigint NOT NULL DEFAULT 1 CHECK (next_invoice_no >= 1),
  initialized_by      uuid NOT NULL,
  initialized_at      timestamptz NOT NULL,
  version             bigint NOT NULL DEFAULT 0
);

CREATE TABLE billing.billing_runs (              -- one daily run; safe to repeat
  id                  uuid PRIMARY KEY,
  run_date            date NOT NULL UNIQUE,
  status              text NOT NULL CHECK (status IN ('running', 'completed', 'failed')),
  invoices_created    int NOT NULL DEFAULT 0,
  errors              jsonb NOT NULL DEFAULT '[]',
  started_at          timestamptz NOT NULL DEFAULT now(),
  finished_at         timestamptz
);

CREATE TABLE billing.processed_events (          -- inbox: each consumed event is applied once
  event_id            uuid PRIMARY KEY,
  processed_at        timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE billing.outbox_events (
  id            uuid PRIMARY KEY,
  tenant_id     uuid,
  aggregate     text NOT NULL,
  aggregate_id  uuid NOT NULL,
  event_type    text NOT NULL,
  payload       jsonb NOT NULL,
  occurred_at   timestamptz NOT NULL DEFAULT now(),
  published_at  timestamptz
);
CREATE INDEX billing_outbox_unpublished ON billing.outbox_events (occurred_at) WHERE published_at IS NULL;

CREATE TABLE billing.idempotency_keys (
  tenant_id     uuid NOT NULL,
  key           text NOT NULL,
  request_hash  bytea NOT NULL,
  status_code   int,
  response      jsonb,
  created_at    timestamptz NOT NULL DEFAULT now(),
  expires_at    timestamptz NOT NULL,
  PRIMARY KEY (tenant_id, key)
);

-- Issued invoices are never edited (data model §6): once an invoice
-- leaves draft, what it says is fixed for every role, the owner included,
-- and it never goes back to draft. Payments, credits, eTIMS, delivery and
-- voiding still move it. A violation is check_violation, as the CHECKs'.
-- +goose StatementBegin
CREATE FUNCTION billing.invoice_fixed_once_issued() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
  IF OLD.status <> 'draft' AND (
       NEW.status = 'draft'
    OR NEW.tenant_id      IS DISTINCT FROM OLD.tenant_id
    OR NEW.number         IS DISTINCT FROM OLD.number
    OR NEW.kind           IS DISTINCT FROM OLD.kind
    OR NEW.source_key     IS DISTINCT FROM OLD.source_key
    OR NEW.country_code   IS DISTINCT FROM OLD.country_code
    OR NEW.currency       IS DISTINCT FROM OLD.currency
    OR NEW.period_start   IS DISTINCT FROM OLD.period_start
    OR NEW.period_end     IS DISTINCT FROM OLD.period_end
    OR NEW.subtotal_minor IS DISTINCT FROM OLD.subtotal_minor
    OR NEW.tax_minor      IS DISTINCT FROM OLD.tax_minor
    OR NEW.total_minor    IS DISTINCT FROM OLD.total_minor
    OR NEW.bill_to        IS DISTINCT FROM OLD.bill_to
    OR NEW.issued_at      IS DISTINCT FROM OLD.issued_at
    OR NEW.pre_v4         IS DISTINCT FROM OLD.pre_v4) THEN
    RAISE EXCEPTION 'invoice % is issued and can''t be edited; correct it with a credit note', OLD.id
      USING ERRCODE = 'check_violation';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER invoice_fixed_once_issued BEFORE UPDATE ON billing.invoices
  FOR EACH ROW EXECUTE FUNCTION billing.invoice_fixed_once_issued();

-- Lines are written only while their invoice is a draft. An unknown
-- invoice is left to the foreign key, so its error isn't masked; the
-- lookup runs as the caller, so RLS still applies.
-- +goose StatementBegin
CREATE FUNCTION billing.invoice_lines_only_on_drafts() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog AS $$
DECLARE
  l billing.invoice_lines;
BEGIN
  IF TG_OP = 'DELETE' THEN l := OLD; ELSE l := NEW; END IF;
  IF EXISTS (SELECT 1 FROM billing.invoices i
             WHERE i.id = l.invoice_id AND i.tenant_id = l.tenant_id AND i.status <> 'draft') THEN
    RAISE EXCEPTION 'invoice % is issued; its lines can''t change', l.invoice_id
      USING ERRCODE = 'check_violation';
  END IF;
  IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER invoice_lines_only_on_drafts BEFORE INSERT OR UPDATE OR DELETE ON billing.invoice_lines
  FOR EACH ROW EXECUTE FUNCTION billing.invoice_lines_only_on_drafts();

-- Roles (webhooks' and payments' pattern). billing_service holds the
-- service's privileges; its login role is granted it (with inheritance)
-- and doesn't own the tables, so these grants are a real limit. Updates
-- are by column: an invoice's tenant, kind, source and country, a line, a
-- payment, a credit note's amounts, a pay link's token and an eTIMS
-- request are never rewritten, and nothing but an idempotency key is ever
-- deleted.
--
-- billing_system finds work across clients: the daily run, the dunning,
-- eTIMS and ledger sweeps, staff's queues, and a Pay now link by its
-- token's hash. It reads, and writes only a link's last_opened_at; the
-- work itself happens in the client's own transaction. It's NOLOGIN,
-- granted WITH INHERIT FALSE so it applies only inside
-- db.Pool.WithRoleTx (1.8's lesson).
CREATE ROLE billing_service NOLOGIN;
CREATE ROLE billing_system NOLOGIN;
GRANT billing_system TO billing_service WITH INHERIT FALSE;
GRANT billing_system TO CURRENT_USER WITH INHERIT FALSE;

GRANT USAGE ON SCHEMA billing TO billing_service, billing_system;
GRANT SELECT ON ALL TABLES IN SCHEMA billing TO billing_service, billing_system;
GRANT INSERT ON ALL TABLES IN SCHEMA billing TO billing_service;

GRANT UPDATE (billing_day, mode, credit_limit_minor, payment_terms_days, auto_pay, auto_pay_sources,
  auto_pay_card_id, billing_email, billing_name, tax_pin, postal_address, version, updated_at)
  ON billing.billing_profiles TO billing_service;
GRANT UPDATE (effective_to, status, decided_by, decided_at) ON billing.plans TO billing_service;
GRANT UPDATE (status, next_bill_on, cancelled_at) ON billing.subscriptions TO billing_service;
GRANT UPDATE (status, next_bill_on, suspended_at, released_on, suspension_due_at, suspension_invoice_id, version)
  ON billing.billable_assets TO billing_service;
GRANT UPDATE (tokens, net_minor, tax_minor, batches, events, receivable_minor) ON billing.usage_accruals TO billing_service;
GRANT UPDATE (prefix, next_value) ON billing.number_series TO billing_service;
GRANT UPDATE (number, status, period_start, period_end, subtotal_minor, tax_minor, total_minor, paid_minor,
  credited_minor, bill_to, issued_at, due_at, paid_at, voided_at, void_reason, voided_by, auto_pay_attempted_at, ledger_transaction_id,
  pdf_object_key, etims_status, etims_number, etims_signature, etims_next_attempt_at, void_transaction_id,
  delivered_at, version, etims_invoice_no, etims_receipt, etims_first_attempt_at)
  ON billing.invoices TO billing_service;
GRANT UPDATE (number, status, etims_status, etims_number, etims_signature, etims_next_attempt_at, approved_by,
  rejected_by, rejection_reason, decided_at, issued_at, ledger_transaction_id, reversal_id, delivered_at, version,
  receivable_minor, wallet_credit_minor,                -- task 9.9: the split is decided at approval
  etims_invoice_no, etims_receipt, etims_first_attempt_at,   -- task 9.10a
  pdf_object_key)                                           -- task 9.10b
  ON billing.credit_notes TO billing_service;
GRANT UPDATE (status, last_opened_at) ON billing.pay_links TO billing_service;
GRANT UPDATE (scheduled_for, done_at, outcome) ON billing.dunning_steps TO billing_service;
GRANT UPDATE (response, outcome) ON billing.etims_submissions TO billing_service;
GRANT UPDATE (tin, branch_id, device_serial, cmc_key_ciphertext, kms_key_id, sdc_id, mrc_no, next_invoice_no, initialized_by,
  initialized_at, version) ON billing.etims_devices TO billing_service;   -- task 9.10a
GRANT UPDATE (status, invoices_created, errors, started_at, finished_at) ON billing.billing_runs TO billing_service;
GRANT UPDATE ON billing.outbox_events, billing.idempotency_keys TO billing_service;
GRANT DELETE ON billing.idempotency_keys TO billing_service;

GRANT UPDATE (last_opened_at) ON billing.pay_links TO billing_system;

-- Row-level security: the standard tenant policy on every client table
-- (data model §1), and billing_system's reads across clients. plans,
-- number_series, billing_runs, processed_events, outbox_events and
-- idempotency_keys are global, as in the other schemas.

ALTER TABLE billing.billing_profiles ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing.billing_profiles FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing.billing_profiles
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON billing.billing_profiles FOR SELECT TO billing_system USING (true);

ALTER TABLE billing.subscriptions ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing.subscriptions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing.subscriptions
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON billing.subscriptions FOR SELECT TO billing_system USING (true);

ALTER TABLE billing.billable_assets ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing.billable_assets FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing.billable_assets
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON billing.billable_assets FOR SELECT TO billing_system USING (true);

ALTER TABLE billing.usage_accruals ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing.usage_accruals FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing.usage_accruals
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON billing.usage_accruals FOR SELECT TO billing_system USING (true);

ALTER TABLE billing.invoices ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing.invoices FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing.invoices
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON billing.invoices FOR SELECT TO billing_system USING (true);

ALTER TABLE billing.invoice_lines ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing.invoice_lines FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing.invoice_lines
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON billing.invoice_lines FOR SELECT TO billing_system USING (true);

ALTER TABLE billing.invoice_payments ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing.invoice_payments FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing.invoice_payments
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON billing.invoice_payments FOR SELECT TO billing_system USING (true);

ALTER TABLE billing.credit_notes ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing.credit_notes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing.credit_notes
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON billing.credit_notes FOR SELECT TO billing_system USING (true);

ALTER TABLE billing.credit_note_lines ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing.credit_note_lines FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing.credit_note_lines
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON billing.credit_note_lines FOR SELECT TO billing_system USING (true);

ALTER TABLE billing.pay_links ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing.pay_links FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing.pay_links
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON billing.pay_links FOR SELECT TO billing_system USING (true);
CREATE POLICY system_update ON billing.pay_links FOR UPDATE TO billing_system USING (true) WITH CHECK (true);

ALTER TABLE billing.dunning_steps ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing.dunning_steps FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing.dunning_steps
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON billing.dunning_steps FOR SELECT TO billing_system USING (true);

ALTER TABLE billing.etims_submissions ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing.etims_submissions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing.etims_submissions
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
CREATE POLICY system_read ON billing.etims_submissions FOR SELECT TO billing_system USING (true);

-- +goose Down
DROP TABLE billing.idempotency_keys;
DROP TABLE billing.outbox_events;
DROP TABLE billing.processed_events;
DROP TABLE billing.billing_runs;
DROP TABLE billing.etims_devices;
DROP TABLE billing.etims_submissions;
DROP TABLE billing.dunning_steps;
DROP TABLE billing.pay_links;
DROP TABLE billing.credit_note_lines;
DROP TABLE billing.credit_notes;
DROP TABLE billing.invoice_payments;
DROP TABLE billing.invoice_lines;
DROP TABLE billing.invoices;
DROP TYPE billing.invoice_status;
DROP TYPE billing.invoice_kind;
DROP TABLE billing.number_series;
DROP TABLE billing.usage_accruals;
DROP TABLE billing.billable_assets;
DROP TYPE billing.asset_kind;
DROP TABLE billing.subscriptions;
DROP TABLE billing.plans;
DROP TABLE billing.billing_profiles;
DROP FUNCTION billing.invoice_lines_only_on_drafts();
DROP FUNCTION billing.invoice_fixed_once_issued();
DROP SCHEMA billing;
DROP ROLE billing_system;
DROP ROLE billing_service;
