# VASPRO v4 Data Model

Oct 12, 2026 · @Fred Kairu

This is the v4 data model. Part 1 sets the rules every service schema follows, and designs the three foundation services the rest depend on: identity, accounts and KYC, and the ledger. Each service gets an entity-relationship diagram, PostgreSQL table definitions with keys and indexes, its events, and how its v3 tables map across. Part 2 adds billing and payments (sections 6 and 7), and Parts 3 and 4 follow in the same format. Flows referred to here are in [VASPRO v4 System Design: Core Flows](https://claude.ai/code/artifact/e41284c4-aa32-45a8-ba2e-484b736454a4).

## Decisions applied (12 and 21 Oct 2026)

| Decision | Effect on the data model |
| --- | --- |
| Each client buys tokens at its own price, fixed at purchase (21 Oct; replaces "tokens are worth the same as money") | A token is one unit of a service: one SMS unit, one USSD session unit. Its price comes from `token_prices` when the client buys: the list price with its volume tiers, or the client's negotiated deal. Each purchase is a lot with the price locked, so a new deal applies from the next purchase and units already bought keep their price. Airtime tokens stay at one currency unit each. |
| VAT is charged on use | Buying tokens moves the client's own money between wallets and carries no tax. Each usage posting splits its value into revenue and VAT payable, and monthly usage invoices (Part 2) are built from those lines. |
| VASPRO does not hold client collections | There is no collection wallet in the ledger. Collections are records of payments into the client's own paybill (Payments, Part 2), not ledger money. Premium MT revenue share is still money VASPRO owes clients, so it stays as a payable. |
| SMS sending stays in the existing SMS engine | Messaging (Part 3) keeps no SMPP binds or failover state. It stores the country-pack routes it chooses from, a log of each hand-off to the engine, and the DLR mapping tables. |
| Payouts leave from the client's own shortcode, like collections | No payout float in the ledger. Payments stores each client's rail accounts and encrypted credentials, and VASPRO's fee on each payout is held and settled in the client's payments token wallet like any other usage. |
| Allocating money to a service is final for the client (21 Oct) | No transaction type moves tokens back to the main wallet. Only an approved reversal can claw back unused tokens, for fraud, a chargeback or closing an account. |
| Code, shortcode and sender ID rentals are billed by invoice (21 Oct) | Rentals stay in Billing's billable assets register and monthly invoices, paid by auto-pay from the main wallet or by Pay now. They are not token purchases. USSD sessions and SMS still draw on their token wallets. |
| Uploaded files are temporary (16 Nov) | Contact and campaign files are deleted 2 days after processing ends, payout files 30 days after. The rows taken from them are the record. See §8. |

## 1. Shared rules

Every service schema follows the same rules, so any engineer can read any schema and the same classes of bug are designed out everywhere.

| Rule | Choice | Why |
| --- | --- | --- |
| Engine and ownership | PostgreSQL 16, one schema per service. A service never reads another service's schema; it calls its API or consumes its events | Clear ownership; services can be split onto separate databases later without rewrites |
| Tenancy | `tenant_id uuid NOT NULL` on every client-owned row, enforced by PostgreSQL row-level security on the session setting `app.tenant_id` | A forgotten `WHERE` clause cannot leak another client's data |
| Primary keys | UUIDv7 (time-ordered). APIs expose prefixed forms such as `msg_…` and `inv_…` | Index-friendly, sortable by time, nothing to enumerate |
| Money | `bigint` in minor units with a `char(3)` ISO currency code; never float. A currency table holds the exponent (KES and TZS 2, UGX 0) | Exact arithmetic in every currency |
| Time | `timestamptz`, stored in UTC; each tenant stores its time zone | One clock; screens convert |
| Identity data | Emails as `citext` (case-insensitive), phones in E.164 | Email is the unique sign-in identity; any country's phone fits |
| Statuses | Enum types or text with a `CHECK` list; no magic numbers | Replaces v3 codes such as 11, 14 and 50 |
| Audit | `created_at`, `updated_at`, and `created_by` where a person acts; sensitive actions also go to an append-only security or audit log | Who did what, when |
| Deletion | Money and journal rows are never updated or deleted. Other rows use `deleted_at` only where a user can restore them | The ledger is append-only by design |
| Personal data | Columns holding personal data are listed in a data catalogue. Files (IDs, certificates) live in encrypted object storage, and the database keeps only a reference and hash. Secrets are Argon2id hashes or KMS-encrypted | Data-subject requests and breach impact stay manageable |
| Concurrency | Mutable rows carry `version` for optimistic locking; balance changes lock the balance row inside one transaction | No double spending under load |
| Idempotency | An `idempotency_keys` table in each schema stores the request hash and the first response | Retries return the original result |
| Events | A transactional outbox: the event row is written in the same database transaction as the change, and a relay publishes it to the event bus | No lost events, and no events for changes that rolled back |
| Naming | snake\_case, plural table names, `_id` for references, `_at` for timestamps, `_minor` for money | Predictable to read and query |
| Consuming events | A schema that consumes events keeps a processed\_events table (event\_id as primary key), written in the same transaction as the change the event causes | A redelivered event is never applied twice |

The two tables every schema carries, and the row-level security pattern:

```sql
CREATE TABLE outbox_events (
  id            uuid PRIMARY KEY,               -- UUIDv7
  tenant_id     uuid,
  aggregate     text NOT NULL,                  -- e.g. 'wallet', 'user'
  aggregate_id  uuid NOT NULL,
  event_type    text NOT NULL,                  -- e.g. 'tokens.purchased'
  payload       jsonb NOT NULL,
  occurred_at   timestamptz NOT NULL DEFAULT now(),
  published_at  timestamptz
);
CREATE INDEX outbox_unpublished ON outbox_events (occurred_at) WHERE published_at IS NULL;

CREATE TABLE idempotency_keys (
  tenant_id     uuid NOT NULL,
  key           text NOT NULL,
  request_hash  bytea NOT NULL,                 -- same key with a different body is rejected
  status_code   int,
  response      jsonb,
  created_at    timestamptz NOT NULL DEFAULT now(),
  expires_at    timestamptz NOT NULL,
  PRIMARY KEY (tenant_id, key)
);

-- On every client-owned table:
ALTER TABLE <table> ENABLE ROW LEVEL SECURITY;
ALTER TABLE <table> FORCE ROW LEVEL SECURITY; -- binds the table owner too, not just other roles
CREATE POLICY tenant_isolation ON <table>
  USING      (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
  WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);
```

`current_setting(name, true)` (the `missing_ok` form) is required, not optional: with a pooled connection, a query that runs outside `db.WithTenantTx` must fail closed to zero rows, not error — and plain `current_setting(name)` errors instead when the setting was never touched in that session. `nullif(..., '')` is required too, for a reason that only shows up under connection pooling and is easy to miss testing against a single fresh connection: once a session has run `SET LOCAL`/`set_config(name, value, true)` inside any transaction, `current_setting(name, true)` after that transaction ends returns `''` (empty string), not `NULL`, even though the setting is unset again — casting `''::uuid` errors, so without `nullif` a later query on the same pooled connection, outside any `WithTenantTx`, raises an error instead of returning no rows. `WITH CHECK` (not just `USING`) is what makes an `INSERT`/`UPDATE` into another tenant's rows fail, not merely invisible.

## 2. Schema map

Each of the 14 services owns one schema; only high-volume event data and short-lived state live outside PostgreSQL. This part designs the first three; the rest follow in the order the build needs them.

| Service | Schema | Owns | Also uses | Designed in |
| --- | --- | --- | --- | --- |
| Identity and access | `identity` | Users, passkeys, TOTP, sessions, API clients, SMPP accounts, SSO, signing keys | Redis: rate limits | Part 1 |
| Accounts and KYC | `accounts` | Tenants, memberships, roles, service selections, KYC and KYB checks, documents | Object storage: documents | Part 1 |
| Ledger and wallets | `ledger` | Ledger accounts, balances, token prices and lots, rate cards, tax rates, holds, journal, reversals | — | Part 1 |
| Billing and invoicing | `billing` | Billable assets, plans, invoices, credit notes, Pay now links, dunning | Object storage: PDFs | Part 2 |
| Payments | `payments` | Payment intents, client paybills and tills, collection notices, payouts, rail credentials, reconciliation | — | Part 2 |
| Messaging orchestrator | `messaging` | Message requests, campaigns, routes, client limits, MT subscriptions | ClickHouse: per-message events; Redis: limit counters | Part 3 |
| USSD gateway | `ussd` | Codes, apps, menu versions | Redis: live sessions; ClickHouse: session events | Part 3, §14 |
| Contacts and consent | `contacts` | Contacts, groups, consents, suppression lists | — | Part 3 |
| Applications | `applications` | Applications, per-network items, MNO options, ops tickets | Object storage | Part 3: section 13 |
| Verify and lookup | `verify` | Verifications, lookups | Redis | Part 4 |
| Journeys and AI agents | `journeys` | Flows, runs, conversations | — | Part 4 |
| Surveys and rewards | `surveys` | Surveys, questions, responses, incentives | — | Part 4 |
| Webhooks and reporting | `webhooks` | Endpoints, deliveries | ClickHouse: reports | Part 4 (section 8) |
| Monitoring and alerting | `monitoring` | Rules, incidents, notifications | Prometheus, ClickHouse | Part 4 |

## 3. Identity and access (`identity`)

Identity knows who a person or machine is and nothing about what they may do inside an account; that belongs to Accounts (section 4). A user is one verified email address, and a phone number is optional profile data.

&#91;embedded content: identity schema · 11 tables\]

```sql
CREATE SCHEMA identity;
CREATE TYPE identity.user_status AS ENUM ('active', 'locked', 'disabled');
CREATE TYPE identity.environment AS ENUM ('sandbox', 'live');
CREATE TYPE identity.token_purpose AS ENUM
  ('verify_email', 'reset_password', 'change_email', 'verify_phone', 'step_up');

CREATE TABLE identity.users (
  id                 uuid PRIMARY KEY,
  email              citext NOT NULL UNIQUE,         -- the sign-in identity
  email_verified_at  timestamptz,
  full_name          text NOT NULL,
  phone_e164         text CHECK (phone_e164 ~ '^\+[1-9][0-9]{6,14}$'),
  phone_verified_at  timestamptz,
  password_hash      text,                           -- Argon2id; null for passkey-only or Google-only users
  status             identity.user_status NOT NULL DEFAULT 'active',
  locale             text NOT NULL DEFAULT 'en',
  last_sign_in_at    timestamptz,
  version            int NOT NULL DEFAULT 1,
  created_at         timestamptz NOT NULL DEFAULT now(),
  updated_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX users_phone ON identity.users (phone_e164) WHERE phone_e164 IS NOT NULL;  -- not unique

CREATE TABLE identity.user_passkeys (
  id             uuid PRIMARY KEY,
  user_id        uuid NOT NULL REFERENCES identity.users (id),
  credential_id  bytea NOT NULL UNIQUE,
  public_key     bytea NOT NULL,
  sign_count     bigint NOT NULL DEFAULT 0,
  name           text,                               -- e.g. 'Work laptop'
  created_at     timestamptz NOT NULL DEFAULT now(),
  last_used_at   timestamptz
);
CREATE INDEX user_passkeys_user ON identity.user_passkeys (user_id);

CREATE TABLE identity.user_totp (
  user_id               uuid PRIMARY KEY REFERENCES identity.users (id),
  secret_ciphertext     bytea NOT NULL,              -- encrypted with a KMS key
  confirmed_at          timestamptz,
  recovery_code_hashes  text[] NOT NULL DEFAULT '{}'
);

CREATE TABLE identity.verification_tokens (
  id          uuid PRIMARY KEY,
  user_id     uuid NOT NULL REFERENCES identity.users (id),
  purpose     identity.token_purpose NOT NULL,
  target      text NOT NULL,                         -- the email or phone being checked
  token_hash  bytea NOT NULL UNIQUE,
  attempts    smallint NOT NULL DEFAULT 0,
  expires_at  timestamptz NOT NULL,
  used_at     timestamptz
);

CREATE TABLE identity.sessions (
  id            uuid PRIMARY KEY,
  user_id       uuid NOT NULL REFERENCES identity.users (id),
  tenant_id     uuid,                                -- account currently selected
  ip            inet,
  user_agent    text,
  auth_method   text NOT NULL CHECK (auth_method IN ('password', 'passkey', 'google', 'sso')),
  step_up_at    timestamptz,                         -- last fresh MFA, for sensitive actions
  created_at    timestamptz NOT NULL DEFAULT now(),
  last_seen_at  timestamptz NOT NULL DEFAULT now(),
  expires_at    timestamptz NOT NULL,
  revoked_at    timestamptz
);
CREATE INDEX sessions_active ON identity.sessions (user_id) WHERE revoked_at IS NULL;

CREATE TABLE identity.security_events (
  id           uuid NOT NULL,
  user_id      uuid,
  tenant_id    uuid,
  type         text NOT NULL,                        -- sign_in, sign_in_failed, mfa_enrolled, secret_revealed ...
  ip           inet,
  detail       jsonb NOT NULL DEFAULT '{}',
  occurred_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (id, occurred_at)
) PARTITION BY RANGE (occurred_at);                   -- one partition per month

CREATE TABLE identity.api_clients (
  id            uuid PRIMARY KEY,
  tenant_id     uuid NOT NULL,
  name          text NOT NULL,
  environment   identity.environment NOT NULL,
  scopes        text[] NOT NULL,                     -- e.g. {sms:send, reports:read}
  ip_allowlist  cidr[] NOT NULL DEFAULT '{}',
  expires_at    timestamptz,
  created_by    uuid NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT now(),
  revoked_at    timestamptz
);
CREATE INDEX api_clients_tenant ON identity.api_clients (tenant_id) WHERE revoked_at IS NULL;

CREATE TABLE identity.api_client_secrets (
  id             uuid PRIMARY KEY,
  api_client_id  uuid NOT NULL REFERENCES identity.api_clients (id),
  secret_hash    text NOT NULL,                      -- Argon2id; the secret is shown once
  last4          char(4) NOT NULL,
  created_at     timestamptz NOT NULL DEFAULT now(),
  expires_at     timestamptz,                        -- end of the rotation overlap
  revoked_at     timestamptz
);
CREATE INDEX api_client_secrets_active ON identity.api_client_secrets (api_client_id)
  WHERE revoked_at IS NULL;

CREATE TABLE identity.smpp_accounts (
  id             uuid PRIMARY KEY,
  tenant_id      uuid NOT NULL,
  system_id      text NOT NULL UNIQUE,
  password_hash  text NOT NULL,
  ip_allowlist   cidr[] NOT NULL,
  max_binds      smallint NOT NULL,
  max_tps        int NOT NULL,
  environment    identity.environment NOT NULL,
  status         text NOT NULL CHECK (status IN ('active', 'suspended'))
);

CREATE TABLE identity.sso_connections (
  id         uuid PRIMARY KEY,
  tenant_id  uuid NOT NULL,
  protocol   text NOT NULL CHECK (protocol IN ('saml', 'oidc')),
  domain     citext NOT NULL UNIQUE,                 -- users at this domain sign in by SSO
  config     jsonb NOT NULL,                         -- metadata URL, client ID; secrets in KMS
  enabled    boolean NOT NULL DEFAULT true
);

CREATE TABLE identity.user_identities (            -- external sign-in accounts linked to a user
  id              uuid PRIMARY KEY,
  user_id         uuid NOT NULL REFERENCES identity.users (id),
  provider        text NOT NULL CHECK (provider IN ('google')),   -- more later, e.g. microsoft, apple
  subject         text NOT NULL,                     -- the provider's stable user ID (OIDC sub), never the email
  email_at_link   citext NOT NULL,                   -- the email the provider reported when linked
  hosted_domain   text,                              -- Google Workspace domain (hd claim), if any
  linked_at       timestamptz NOT NULL DEFAULT now(),
  last_used_at    timestamptz,
  UNIQUE (provider, subject),
  UNIQUE (user_id, provider)                         -- one Google account per user
);

CREATE TABLE identity.signing_keys (                -- global: published as the JWKS
  kid          text PRIMARY KEY,
  algorithm    text NOT NULL,                        -- EdDSA
  public_key   bytea NOT NULL,
  private_ref  text NOT NULL,                        -- KMS reference, never the key itself
  status       text NOT NULL CHECK (status IN ('active', 'retiring', 'retired')),
  created_at   timestamptz NOT NULL DEFAULT now()
);
```

- **SMPP passwords** are limited to 8 characters by the SMPP 3.4 protocol, so SMPP accounts always require an IP allowlist and TLS.
- **Up to two active secrets per API client:** the service enforces this, and the rotation overlap ends at `expires_at`.
- **Sessions** live in PostgreSQL for listing and revoking, and are cached in Redis for the gateway's per-request check.

**Events**

| Event | When |
| --- | --- |
| `user.registered` | Sign-up completed |
| `user.email_verified` | Email link used |
| `user.mfa_enrolled` | Passkey or TOTP added |
| `user.locked` | Too many failed sign-ins, or staff action |
| `api_client.created`, `api_client.secret_rotated`, `api_client.revoked` | Credential lifecycle |
| `session.revoked` | Sign-out everywhere, or admin action |

**From v3**

| v3 table or column | v4 | Notes |
| --- | --- | --- |
| `user` (email\_address, full\_names, password) | `identity.users` | Users without a unique email are flagged and must add one at first v4 sign-in |
| `user.password` | `identity.users.password_hash` | v3 stores bcrypt of an MD5 of the password. v4 checks it that way once, then re-hashes with Argon2id |
| `profile` (msisdn, network) | `identity.users.phone_e164` | Kept as optional profile data; `msisdn_hash` is dropped |
| `google2fa_secret`, `google2fa_enabled` | `identity.user_totp` | Secret re-encrypted with KMS on import |
| `user_login` (codes and attempts) | `identity.verification_tokens`, `security_events` | Codes are stored hashed; attempt counters move to Redis |
| `user_client_map.api_token`, `access_token` | `identity.api_clients`, `api_client_secrets` | Not migrated: clients create new credentials. A v3-compatible gateway route can accept old tokens for a set period |
| `clients.allow_okta_login` | `identity.sso_connections` | One row per client that used Okta |

## 4. Accounts and KYC (`accounts`)

A tenant is one client account. Accounts records who belongs to it and with what role, which services it chose at onboarding, and every verification that moved it up a tier. Resellers are tenants whose clients are sub-account tenants underneath them.

&#91;embedded content: accounts schema · 12 tables\]

```sql
CREATE SCHEMA accounts;
CREATE TYPE accounts.tier AS ENUM ('sandbox', 'starter', 'business', 'financial');
CREATE TYPE accounts.tenant_type AS ENUM ('direct', 'reseller', 'sub_account');

CREATE TABLE accounts.tenants (
  id                uuid PRIMARY KEY,
  type              accounts.tenant_type NOT NULL DEFAULT 'direct',
  parent_tenant_id  uuid REFERENCES accounts.tenants (id),   -- a reseller's clients
  legal_name        text,
  display_name      text NOT NULL,
  country_code      char(2) NOT NULL,                       -- selects the country pack
  timezone          text NOT NULL,                          -- e.g. Africa/Nairobi
  default_currency  char(3) NOT NULL,
  region            text NOT NULL,                          -- data residency tag
  tier              accounts.tier NOT NULL DEFAULT 'sandbox',
  status            text NOT NULL DEFAULT 'active'
                    CHECK (status IN ('active', 'suspended', 'archived')),
  billing_email     citext,
  version           int NOT NULL DEFAULT 1,
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX tenants_parent ON accounts.tenants (parent_tenant_id) WHERE parent_tenant_id IS NOT NULL;

CREATE TABLE accounts.roles (
  id           uuid PRIMARY KEY,
  tenant_id    uuid REFERENCES accounts.tenants (id),    -- null = built-in role
  name         text NOT NULL,                            -- Admin, Developer, Finance, Viewer ...
  permissions  text[] NOT NULL,                          -- e.g. {sms:send, payouts:approve}
  UNIQUE NULLS NOT DISTINCT (tenant_id, name)
);

CREATE TABLE accounts.memberships (
  tenant_id   uuid NOT NULL REFERENCES accounts.tenants (id),
  user_id     uuid NOT NULL,                             -- identity.users
  role_id     uuid NOT NULL REFERENCES accounts.roles (id),
  status      text NOT NULL CHECK (status IN ('invited', 'active', 'removed')),
  invited_by  uuid,
  created_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, user_id)
);
CREATE INDEX memberships_user ON accounts.memberships (user_id);   -- 'which accounts am I in?'

CREATE TABLE accounts.services (                       -- global catalogue
  code              text PRIMARY KEY,                  -- sms, whatsapp, ussd, airtime, payouts ...
  name              text NOT NULL,
  default_min_tier  accounts.tier NOT NULL
);

CREATE TABLE accounts.service_country_rules (          -- global: country pack overrides
  service_code  text NOT NULL REFERENCES accounts.services (code),
  country_code  char(2) NOT NULL,
  min_tier      accounts.tier NOT NULL,
  enabled       boolean NOT NULL DEFAULT true,
  PRIMARY KEY (service_code, country_code)
);

CREATE TABLE accounts.tenant_services (                -- choices made at onboarding
  tenant_id     uuid NOT NULL REFERENCES accounts.tenants (id),
  service_code  text NOT NULL REFERENCES accounts.services (code),
  status        text NOT NULL CHECK (status IN ('selected', 'enabled', 'suspended')),
  selected_at   timestamptz NOT NULL DEFAULT now(),
  enabled_at    timestamptz,
  PRIMARY KEY (tenant_id, service_code)
);

CREATE TABLE accounts.tier_caps (                      -- global: staff-set limits, e.g. Tier 1 SMS per day (KE starter seeded in 7.4)
  country_code  char(2) NOT NULL,
  tier          accounts.tier NOT NULL,
  metric        text NOT NULL,                         -- sms_per_day, spend_per_day_minor ...
  period        text NOT NULL CHECK (period IN ('day', 'month')),
  value         bigint NOT NULL,
  PRIMARY KEY (country_code, tier, metric, period)
);

CREATE TABLE accounts.business_profiles (
  id                   uuid PRIMARY KEY,
  tenant_id            uuid NOT NULL UNIQUE REFERENCES accounts.tenants (id),
  registry             text NOT NULL,                  -- BRS, BRELA, URSB
  registration_number  text NOT NULL,
  registered_name      text NOT NULL,
  tax_id               text,                           -- KRA PIN, TIN
  registered_address   text,
  verified_at          timestamptz
);
CREATE INDEX business_profiles_registration ON accounts.business_profiles (registry, registration_number);

CREATE TABLE accounts.beneficial_owners (
  id                   uuid PRIMARY KEY,
  tenant_id            uuid NOT NULL,
  business_profile_id  uuid NOT NULL REFERENCES accounts.business_profiles (id),
  full_name            text NOT NULL,
  role                 text NOT NULL CHECK (role IN ('director', 'owner', 'signatory')),
  ownership_pct        numeric(5,2),
  screened_at          timestamptz,
  screening_result     text CHECK (screening_result IN ('clear', 'match', 'review'))
);

CREATE TABLE accounts.documents (
  id           uuid PRIMARY KEY,
  tenant_id    uuid NOT NULL REFERENCES accounts.tenants (id),
  type         text NOT NULL,          -- national_id, passport, incorporation_cert, tax_certificate, authorisation_letter
  storage_key  text NOT NULL,          -- encrypted object storage; the file is never in the database
  sha256       bytea NOT NULL,
  mime_type    text NOT NULL,
  size_bytes   int NOT NULL,
  status       text NOT NULL CHECK (status IN ('received', 'accepted', 'rejected', 'expired')),
  expires_at   date,
  uploaded_by  uuid NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX documents_tenant_type ON accounts.documents (tenant_id, type);

CREATE TABLE accounts.kyc_checks (
  id            uuid PRIMARY KEY,
  tenant_id     uuid NOT NULL REFERENCES accounts.tenants (id),
  kind          text NOT NULL CHECK (kind IN ('individual', 'business', 'screening')),
  subject_id    uuid NOT NULL,         -- a user, business profile or beneficial owner
  provider      text NOT NULL,         -- adapter name; the vendor is still to be chosen
  provider_ref  text,
  status        text NOT NULL CHECK (status IN ('pending', 'passed', 'review', 'failed', 'expired')),
  result        jsonb NOT NULL DEFAULT '{}',   -- summary only; the full report stays with the provider
  reviewed_by   uuid,
  decided_at    timestamptz,
  expires_at    timestamptz,
  created_at    timestamptz NOT NULL DEFAULT now(),
  UNIQUE (provider, provider_ref)
);
CREATE INDEX kyc_checks_tenant ON accounts.kyc_checks (tenant_id, created_at DESC);
CREATE INDEX kyc_checks_review ON accounts.kyc_checks (created_at) WHERE status = 'review';  -- staff queue

CREATE TABLE accounts.tier_changes (
  id            uuid PRIMARY KEY,
  tenant_id     uuid NOT NULL REFERENCES accounts.tenants (id),
  from_tier     accounts.tier NOT NULL,
  to_tier       accounts.tier NOT NULL,
  reason        text NOT NULL,
  kyc_check_id  uuid REFERENCES accounts.kyc_checks (id),
  changed_by    uuid,                  -- null when automatic
  created_at    timestamptz NOT NULL DEFAULT now()
);
```

- **A tenant's tier only changes through `tier_changes`,** written in the same transaction as the update to `tenants.tier`, so every promotion and demotion has a reason and, where relevant, a KYC check behind it.
- **Documents are uploaded once** and referenced by Applications (Part 3) and reversals (section 5), so a client never uploads the same certificate twice.
- **Business profiles are not unique per registration number.** An agency may run several accounts for one company, so duplicates are flagged for review instead of blocked.

**Events**

| Event | When |
| --- | --- |
| `tenant.created` | Sign-up creates the sandbox account |
| `tenant.tier_changed` | Any promotion or demotion, with the reason |
| `tenant.suspended`, `tenant.reactivated` | Staff action or unpaid invoices |
| `service.selected`, `service.enabled` | Onboarding choices, and the tier being reached |
| `kyc.check_started`, `kyc.check_decided` | Each verification run |
| `membership.invited`, `membership.joined`, `membership.removed` | Team changes |

**From v3**

| v3 table | v4 | Notes |
| --- | --- | --- |
| `clients` (client\_name, client\_email, country\_id) | `accounts.tenants` | `country_id` becomes an ISO country code; `client_email` becomes `billing_email` |
| `user_client_map` | `accounts.memberships` | One row per user per client; `permission_acl` becomes a role |
| `client_authentication`, `client_auth_roles`, `user_permission` | `accounts.roles` | Permission names are redefined per v4 service, such as `sms:send` |
| `client_resellers`, `client_reseller_accounts` | `tenants.type`, `parent_tenant_id` | Resellers become parent tenants and their clients sub-accounts |
| `client_services` (unit\_cost, discount) | `tenant_services` plus `ledger.token_prices` | The selection stays here; client-specific prices move to the ledger's token prices |
| Sign-up `national_id`, `date_of_birth` | `kyc_checks`, `documents` | Self-declared v3 values are not trusted; Tier 1 KYC verifies again |
| `client_billingmode` | Billing (Part 2) | Pre-paid or post-paid becomes a billing plan setting |
| `clients_leads`, `client_referral` | Part 4 | Sales and referral data is not a foundation concern |

## 5. Ledger and wallets (`ledger`)

Every shilling, shilling-worth of tokens and tax amount moves only through balanced journal entries: each transaction's debits equal its credits. Wallet balances are a copy kept in step inside the same database transaction, and a nightly job rebuilds them from the journal to prove they still agree.

&#91;embedded content: ledger schema · 14 tables\]

**Account types.** Each client gets one main wallet per currency, one service wallet per service it uses, and a bonus account. VASPRO's own side holds clearing, suspense, revenue, tax and payable accounts. There is no collection wallet, because client collections never pass through VASPRO.

| Type | Owner | Holds |
| --- | --- | --- |
| `main_wallet` | Client, one per currency | Money paid in by top-up |
| `service_wallet` | Client, one per service and currency | Money turned into tokens for that service |
| `bonus` | Client | Promo credit and migrated v3 bonus; usable on any service unless restricted |
| `receivable` | Client | Unpaid invoices and recorded debts |
| `revenue_share_payable`, `commission_payable` | Client | Premium MT revenue share and reseller commissions owed to the client |
| `provider_clearing` | VASPRO, one per rail | Money a rail (e.g. M-Pesa KE) owes VASPRO until it settles |
| `suspense`, `reversal_clearing` | VASPRO | Unmatched incoming money; approved reversals not yet paid back |
| `revenue` | VASPRO, one per service | Net usage revenue |
| `tax_payable` | VASPRO, one per tax and country | VAT collected on use |

```sql
CREATE SCHEMA ledger;
CREATE EXTENSION IF NOT EXISTS btree_gist;

CREATE TABLE ledger.currencies (
  code            char(3) PRIMARY KEY,       -- KES, TZS, UGX
  minor_exponent  smallint NOT NULL          -- KES 2, TZS 2, UGX 0
);

CREATE TYPE ledger.account_type AS ENUM (
  'main_wallet', 'service_wallet', 'bonus', 'receivable',
  'revenue_share_payable', 'commission_payable',
  'provider_clearing', 'suspense', 'reversal_clearing', 'revenue', 'tax_payable');

CREATE TABLE ledger.accounts (
  id            uuid PRIMARY KEY,
  tenant_id     uuid,                        -- null for VASPRO's own accounts
  type          ledger.account_type NOT NULL,
  service_code  text,                        -- service wallets, revenue, restricted bonus
  rail          text,                        -- provider_clearing, e.g. 'mpesa_ke'
  currency      char(3) NOT NULL REFERENCES ledger.currencies (code),
  status        text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'frozen', 'closed')),
  created_at    timestamptz NOT NULL DEFAULT now(),
  UNIQUE NULLS NOT DISTINCT (tenant_id, type, service_code, rail, currency)
);

CREATE TABLE ledger.balances (               -- a copy of the journal, updated in the same transaction
  account_id     uuid PRIMARY KEY REFERENCES ledger.accounts (id),
  balance_minor  bigint NOT NULL DEFAULT 0,
  held_minor     bigint NOT NULL DEFAULT 0 CHECK (held_minor >= 0),
  version        bigint NOT NULL DEFAULT 0,
  updated_at     timestamptz NOT NULL DEFAULT now()
);
-- Available = balance_minor - held_minor. A trigger stops client wallets going below zero.

CREATE TABLE ledger.token_prices (           -- what a client pays per token: list price, volume tier or negotiated deal
  id               uuid PRIMARY KEY,
  tenant_id        uuid,                     -- null = list price for everyone; set = this client's negotiated deal
  service_code     text NOT NULL,            -- sms, ussd, payments, airtime ...
  currency         char(3) NOT NULL REFERENCES ledger.currencies (code),
  min_tokens       numeric(18,6) NOT NULL DEFAULT 0,   -- volume tier: applies to purchases of at least this many
  minor_per_token  numeric(18,6) NOT NULL CHECK (minor_per_token > 0),  -- e.g. 80 = KES 0.80 per SMS unit
  deal_reference   text,                     -- the signed quote or agreement behind a negotiated price
  status           text NOT NULL CHECK (status IN ('pending_approval', 'active', 'withdrawn')),
  effective_from   timestamptz NOT NULL,
  effective_to     timestamptz,              -- a deal "until 31 March" ends here; the list price applies after
  created_by       uuid NOT NULL,
  approved_by      uuid,
  CHECK (status <> 'active' OR approved_by IS NOT NULL),
  CHECK (approved_by IS NULL OR approved_by <> created_by),   -- maker-checker for every price
  EXCLUDE USING gist (COALESCE(tenant_id, '00000000-0000-0000-0000-000000000000'::uuid) WITH =,
                     service_code WITH =, currency WITH =, min_tokens WITH =,
                     tstzrange(effective_from, effective_to) WITH &&)
    WHERE (status = 'active')                -- one active price per tier at any moment
);
CREATE INDEX token_prices_lookup ON ledger.token_prices (service_code, currency, tenant_id, effective_from DESC)
  WHERE status = 'active';
-- Price at purchase: the client's own active rows for the service if any are in force, otherwise the list rows;
-- of those, the row with the highest min_tokens not above the quantity bought. The price is copied into the lot.

CREATE TABLE ledger.rate_cards (             -- how many tokens one event uses; prices are in token_prices
  id                  uuid PRIMARY KEY,
  tenant_id           uuid,                  -- null = standard; set = a rare per-client exception
  service_code        text NOT NULL,
  country_code        char(2) NOT NULL,
  operator_code       text,                  -- null = any operator in the country
  variant             text,                  -- promotional, transactional, international ...
  tokens_per_event    numeric(18,6) NOT NULL,   -- e.g. 1 per local SMS segment, 3 per international
  prices_include_tax  boolean NOT NULL,
  effective_from      timestamptz NOT NULL,
  effective_to        timestamptz
);
CREATE INDEX rate_cards_lookup ON ledger.rate_cards
  (service_code, country_code, operator_code, tenant_id, effective_from DESC);
CREATE UNIQUE INDEX rate_cards_key ON ledger.rate_cards       -- added in task 7.6
  (tenant_id, service_code, country_code, operator_code, variant, effective_from) NULLS NOT DISTINCT;

CREATE TABLE ledger.tax_rates (
  country_code    char(2) NOT NULL,
  tax_code        text NOT NULL,             -- VAT
  rate            numeric(6,4) NOT NULL,     -- 0.1600 for Kenya
  effective_from  date NOT NULL,
  effective_to    date,
  PRIMARY KEY (country_code, tax_code, effective_from)
);

CREATE TYPE ledger.txn_type AS ENUM (
  'topup', 'token_purchase', 'usage', 'refund', 'bonus_grant', 'invoice_payment',
  'reversal', 'payback', 'adjustment', 'revenue_share', 'migration');

CREATE TABLE ledger.transactions (           -- immutable; a correction is a new transaction
  id               uuid PRIMARY KEY,
  tenant_id        uuid,
  type             ledger.txn_type NOT NULL,
  idempotency_key  text NOT NULL,
  reference_type   text,                     -- payment_intent, usage_batch, invoice, reversal ...
  reference_id     uuid,
  reverses_id      uuid REFERENCES ledger.transactions (id),
  description      text NOT NULL,
  created_by       uuid,                     -- null for system postings
  posted_at        timestamptz NOT NULL DEFAULT now(),
  UNIQUE NULLS NOT DISTINCT (tenant_id, idempotency_key)
);
CREATE INDEX transactions_tenant ON ledger.transactions (tenant_id, posted_at DESC);
CREATE INDEX transactions_reference ON ledger.transactions (reference_type, reference_id);

CREATE TABLE ledger.entries (
  id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  transaction_id  uuid NOT NULL REFERENCES ledger.transactions (id),
  account_id      uuid NOT NULL REFERENCES ledger.accounts (id),
  direction       char(1) NOT NULL CHECK (direction IN ('D', 'C')),
  amount_minor    bigint NOT NULL CHECK (amount_minor > 0),
  tokens          numeric(18,6),             -- on service wallet lines
  tax_code        text,                      -- on tax lines
  currency        char(3) NOT NULL
);
CREATE INDEX entries_account ON ledger.entries (account_id, id);
CREATE INDEX entries_transaction ON ledger.entries (transaction_id);
-- A deferred constraint trigger rejects any transaction whose debits and credits differ per currency.
-- Updates and deletes on transactions and entries are blocked by trigger and by database grants.

CREATE TABLE ledger.token_lots (             -- each purchase and its locked price, used first in, first out
  id                uuid PRIMARY KEY,
  tenant_id         uuid NOT NULL,
  account_id        uuid NOT NULL REFERENCES ledger.accounts (id),       -- the service wallet
  transaction_id    uuid NOT NULL REFERENCES ledger.transactions (id),
  tokens_bought     numeric(18,6) NOT NULL,
  tokens_remaining  numeric(18,6) NOT NULL CHECK (tokens_remaining >= 0),
  minor_per_token   numeric(18,6) NOT NULL,   -- locked at purchase
  token_price_id    uuid NOT NULL REFERENCES ledger.token_prices (id),   -- the list, tier or deal row used
  purchased_at      timestamptz NOT NULL,
  expires_at        timestamptz                -- unused today; ready if tokens ever expire
);
CREATE INDEX token_lots_open ON ledger.token_lots (account_id, purchased_at) WHERE tokens_remaining > 0;

CREATE TABLE ledger.lot_consumptions (
  lot_id          uuid NOT NULL REFERENCES ledger.token_lots (id),
  transaction_id  uuid NOT NULL REFERENCES ledger.transactions (id),
  tokens          numeric(18,6) NOT NULL,
  value_minor     bigint NOT NULL,
  PRIMARY KEY (lot_id, transaction_id)
);

CREATE TABLE ledger.holds (
  id              uuid PRIMARY KEY,
  tenant_id       uuid NOT NULL,
  account_id      uuid NOT NULL REFERENCES ledger.accounts (id),
  reference_type  text NOT NULL,             -- message_request, campaign, payout, ussd_session
  reference_id    uuid NOT NULL,
  amount_minor    bigint NOT NULL CHECK (amount_minor > 0),
  tokens          numeric(18,6),
  status          text NOT NULL CHECK (status IN ('active', 'captured', 'released', 'expired')),
  created_at      timestamptz NOT NULL DEFAULT now(),
  expires_at      timestamptz NOT NULL,
  settled_at      timestamptz,
  UNIQUE (reference_type, reference_id)
);
CREATE INDEX holds_active ON ledger.holds (account_id) WHERE status = 'active';

CREATE TABLE ledger.usage_batches (          -- one journal posting per wallet per settlement window
  id              uuid PRIMARY KEY,
  tenant_id       uuid NOT NULL,
  account_id      uuid NOT NULL REFERENCES ledger.accounts (id),
  window_start    timestamptz NOT NULL,
  window_end      timestamptz NOT NULL,
  events          bigint NOT NULL,           -- e.g. delivered messages in the window
  tokens          numeric(18,6) NOT NULL,
  transaction_id  uuid REFERENCES ledger.transactions (id),
  UNIQUE (account_id, window_start)
);

CREATE TABLE ledger.auto_buy_rules (
  id                 uuid PRIMARY KEY,
  tenant_id          uuid NOT NULL,
  service_code       text NOT NULL,
  currency           char(3) NOT NULL,
  below_tokens       numeric(18,6) NOT NULL,
  buy_tokens         numeric(18,6) NOT NULL,
  enabled            boolean NOT NULL DEFAULT true,
  last_triggered_at  timestamptz,
  UNIQUE (tenant_id, service_code, currency)
);

CREATE TABLE ledger.reversals (
  id                       uuid PRIMARY KEY,
  tenant_id                uuid NOT NULL,
  original_transaction_id  uuid NOT NULL REFERENCES ledger.transactions (id),
  amount_minor             bigint NOT NULL CHECK (amount_minor > 0),
  reason                   text NOT NULL,
  evidence_document_id     uuid,             -- accounts.documents
  status                   text NOT NULL CHECK (status IN ('requested', 'approved', 'rejected',
                             'posted', 'payback_pending', 'paid_back', 'failed')),
  requested_by             uuid NOT NULL,
  approved_by              uuid,
  reversal_transaction_id  uuid REFERENCES ledger.transactions (id),
  payback_reference        text,             -- the Payments service's reference
  created_at               timestamptz NOT NULL DEFAULT now(),
  decided_at               timestamptz,
  CHECK (approved_by IS NULL OR approved_by <> requested_by)   -- maker-checker
);
```

> **Built in tasks 3.1–3.2 (4 Nov 2026, OQ-13, ADR 0010).** Additions to the schema above:
> - **RLS:**
>   - the five tables with `tenant_id NOT NULL` use the standard policy;
>   - `accounts`, `token_prices` and `rate_cards`: a tenant reads its own rows and VASPRO's (tenant_id NULL), and writes only its own;
>   - `transactions`: a tenant's own rows only;
>   - `entries` follow their transaction; a client posting may use the tenant's accounts or VASPRO's;
>   - `balances` follow their account, and `lot_consumptions` their lot;
>   - VASPRO's rows are written only by the NOLOGIN role `ledger_system` (`WithRoleTx`).
> - **Grants:** the service's role `ledger_service` has no UPDATE, DELETE or TRUNCATE on `transactions`, `entries` or `lot_consumptions`, and on `balances` may write only `held_minor`.
> - **CHECKs on accounts:** client types have a tenant and VASPRO's don't; service wallets and revenue name a service; only provider clearing names a rail.
> - **Signs and balance rows:**
>   - balances are kept on each account's normal side (receivable and provider clearing debit-normal, all else credit-normal);
>   - only client accounts have a balance row, kept by a trigger on `entries`;
>   - VASPRO's accounts are summed from their entries (ADR 0010).
> - **Guards:**
>   - each transaction has a debit and a credit and balances per currency, checked at commit;
>   - an entry's currency is its account's;
>   - entries are inserted with their transaction (same database transaction and savepoint);
>   - `transactions`, `entries` and `lot_consumptions` are append-only, TRUNCATE included;
>   - main, service and bonus wallets keep `balance_minor >= 0` and `held_minor <= balance_minor` at commit.

> **Built in task 3.3 (4 Nov 2026, OQ-14).**
> - **`holds.captured_minor`:** set exactly when the hold is captured, from 1 to `amount_minor`.
> - **What a hold contributes to `held_minor`:**
>   - while active, its amount;
>   - once captured, until settled (`settled_at`), the captured amount;
>   - nothing after.
> - **Settlement:** release and a capture carrying its own posting settle the hold at once; 3.5's settlement settles plain captures.
> - **`ledger_system`** reads every line on VASPRO's own accounts, so their balances can be summed from the journal.

> **Built in task 3.4 (4 Nov 2026, OQ-15).**
> - **Rounding:** a purchase costs tokens × price, rounded half-up. A draw from a lot is valued by cumulative rounding, so a lot's draws always sum to its cost.
> - **Token holds:**
>   - service-wallet holds reserve tokens: `balances.held_tokens`, and `holds.captured_tokens` for a capture;
>   - the wallet guard also refuses holding more tokens than the open lots have left, checked on `balances` and `token_lots`;
>   - money holds (main and bonus wallets) keep using `held_minor`.
> - **`token_lots` CHECKs:** bought > 0, remaining ≤ bought, price > 0.
> - **Service wallets:** money moves only through lots, so the generic posting API can't touch them.

> **Built in task 3.5 (4 Nov 2026, OQ-16).**
> - **The batch:** settlement runs once per window (OD-07). Per service wallet, one `usage_batches` row and one `usage` posting cover every token hold captured and unsettled when it runs.
> - **The posting:** it draws the captured tokens FIFO and splits the value drawn into revenue and VAT (the pack's rate in force, VAT-inclusive by the pack's default).
> - **VAT excluded:** the VAT comes from the main wallet, and what it can't cover goes to the receivable.
> - **New columns:**
>   - `holds.captured_events` (the delivered events a token capture covers);
>   - `holds.usage_batch_id`.
> - **New CHECKs on batches:** the window runs forward, events ≥ 0, tokens > 0.
> - **Money holds** are captured only with their posting.
> - **Packs** carry `tax.vat_effective_from`.

> **Built in task 3.6 (4 Nov 2026, OQ-17).**
> - **Expiry:** the expiry job expires active holds past `expires_at` plus one settlement window, and releases what they held; a capture after expiry is refused.
> - **Auto-buy** runs inside a token hold: the rule buys its amount first when the hold would leave fewer tokens than its level or can't be covered, and only if the purchase lets the hold through.
> - **CHECKs:** `auto_buy_rules.below_tokens ≥ 0`, `buy_tokens > 0`.
> - **`ledger_settlement`** also reads active holds, for the expiry job.

> **Built in task 3.7 (9 Nov 2026, OQ-18).** Additions to `reversals`:
> - **Columns:** `kind` (`payback`, `chargeback`, `operator`), `currency`, `clawback_services` (the wallets the maker named, in order), `rejected_by` and `rejection_reason`, `payback_transaction_id`, `payback_attempts`, `last_payback_error`.
> - **CHECKs:** each status carries exactly its decision columns; a rejection is never by its maker; `payback_pending` and `paid_back` only for `payback`, `posted` only for the others; `paid_back` names its pay-back transaction.
> - **Postings:** the reversal (`reverses_id` the top-up) debits the main wallet up to its available balance, then the named wallets' unused, unheld tokens, newest lot first (recorded in `lot_consumptions`); it credits reversal clearing for a pay-back, or the rail's provider clearing for a chargeback or operator reversal. The pay-back moves reversal clearing to provider clearing. No VAT moves: top-ups carry none.
> - **Cap:** the live reversals of a top-up never exceed what it credited, checked under the main wallet's balance lock.
> - **`ledger_reversal_review`** reads reversals across clients for the staff queue. `identity.staff_members.finance_lead` marks finance leads.

> **Built in task 3.8 (9 Nov 2026, OQ-19).** The nightly rebuild compares every copy with the journal and corrects nothing.
> - **`ledger.rebuild_runs`** (an addition): one row per date (`running`, `passed`, `failed`, with counts), claimed by the replica that runs it.
> - **Checks:** every transaction and currency balances; balance rows against entries on the normal side; held money and tokens against holds; each lot's remaining against its consumptions; each service wallet's money against its lots' remaining value; the wallet floor.
> - **Events:** `ledger.rebuild_failed` (P1) or `ledger.rebuild_passed`.
> - **`ledger_audit`** reads every client's journal and copies, only for the rebuild.

> **Built in task 11.7 (15 Dec 2026, your answers of 15 Dec).** Wallet alerts, late captures and uncollected charges, for every token wallet.
> - **Wallet alerts** (`ledger.wallet_alerts`, one row per service wallet once it has a level or has been empty):
>   - a **low-balance level** in tokens, with who set it (`system` or `client`) and when; a level the system computes never replaces a client's. Sandbox wallets have none. `SetLowBalanceLevel` (gRPC) sets it; 0 clears it. ussd sets the USSD wallet's daily (§14).
>   - the **state** (`none`, `low_balance`, `empty`), kept after every change to the wallet's available tokens (holds, captures, releases, expiry, purchases, late captures) and shown on the balances (`alert`, `low_balance_level`).
>   - **`wallet.low_balance`** goes out when available crosses below the level while armed (`low_armed`), then not again until available has risen above it; **`wallet.empty`** when a hold is refused for tokens (in its own transaction, after the refused one) or available reaches 0. Each at most once an hour per wallet (`last_low_at`, `last_empty_at`). Empty clears only when available rises above 0.
>   - Billing emails them (live only) to the billing address and the account's Admins, deduplicated, with a top-up link (`BILLING_DASHBOARD_URL`/billing/top-up?service=…); webhooks delivers them.
> - **Late capture:** a capture of an **expired token hold** (3.6 refused it; money holds still are) holds the tokens again and captures them, unsettled, so settlement posts them, when the wallet's available tokens cover it (`holds.captured_late`, outcome `captured_late`). Otherwise it's an **uncollected charge** (outcome `uncollected`). A repeat answers the same and never charges twice. Both log at error (`alert=ledger_late_capture`, `alert=ledger_uncollected_charge`) and are counted (`ledger.captures.late`).
> - **Uncollected charges** (`ledger.uncollected_charges`, one per hold; `ledger.uncollected_charge_changes`, append-only, the audit trail; `uncollected_charge.changed`): **collected** oldest first when the wallet next covers them, in a manual purchase's transaction and after each settlement window (`ledger_settlement` finds them); or **written off** by staff, maker and checker apart, each with a fresh step-up and the request with a reason (`listUncollectedCharges`, `requestWriteOff`, `approveWriteOff`, `rejectWriteOff`; `ledger_uncollected_review` lists them across clients). A collection racing a pending request wins; the request is recorded void. A charge is never silently dropped.
> - **Balances for API clients:** `listBalances` takes an API client's token (scope `billing:read`): its own account, its environment's wallets only.

```sql
CREATE TABLE ledger.wallet_alerts (
  account_id     uuid PRIMARY KEY REFERENCES ledger.accounts (id),
  tenant_id      uuid NOT NULL,
  level_tokens   numeric(18,6) CHECK (level_tokens > 0),
  level_set_by   text CHECK (level_set_by IN ('system', 'client')),
  level_set_at   timestamptz,                       -- the three together, or none
  state          text NOT NULL DEFAULT 'none' CHECK (state IN ('none', 'low_balance', 'empty')),
  low_armed      boolean NOT NULL DEFAULT true,
  last_low_at    timestamptz,
  last_empty_at  timestamptz
);

ALTER TABLE ledger.holds ADD COLUMN captured_late boolean NOT NULL DEFAULT false;  -- only on a captured hold

CREATE TABLE ledger.uncollected_charges (
  id               uuid PRIMARY KEY,
  tenant_id        uuid NOT NULL,
  account_id       uuid NOT NULL REFERENCES ledger.accounts (id),
  hold_id          uuid NOT NULL UNIQUE REFERENCES ledger.holds (id),
  tokens           numeric(18,6) NOT NULL CHECK (tokens > 0),
  events           bigint NOT NULL CHECK (events > 0),
  status           text NOT NULL CHECK (status IN ('open', 'collected', 'write_off_requested', 'written_off')),
  created_at       timestamptz NOT NULL,
  collected_at     timestamptz,                     -- exactly when collected
  requested_by     uuid,                            -- a requested write-off: who, why and when
  request_reason   text,
  requested_at     timestamptz,
  decided_by       uuid,                            -- written off: never the requester
  decided_at       timestamptz
);

CREATE TABLE ledger.uncollected_charge_changes (   -- append-only
  id          uuid PRIMARY KEY,
  tenant_id   uuid NOT NULL,
  charge_id   uuid NOT NULL REFERENCES ledger.uncollected_charges (id),
  change      text NOT NULL,                        -- recorded, collected, write_off_requested, written_off, write_off_rejected, write_off_voided
  from_status text,
  to_status   text NOT NULL,
  actor       uuid,
  reason      text,
  at          timestamptz NOT NULL
);
```

> **Built in task 3.9 (9 Nov 2026, OQ-20).** No schema change. The dashboard reads balances, statements (each line with the balance after it, from one snapshot), the prices in force and quotes, and buys tokens and sets auto-buy rules, with access checked by accounts (billing:read, billing:manage). Dev environments can credit main wallets from VASPRO's `sandbox` rail clearing (LEDGER_DEV_TOPUPS), as ordinary top-ups.

**Worked example (Kenya, a client deal of KES 0.80 per SMS, renegotiated to KES 0.50; prices include VAT at 16%)**

| Step | Debit | Credit | KES | SMS units |
| --- | --- | --- | --- | --- |
| 1. Client tops up by M-Pesa | Provider clearing (M-Pesa KE) | Main wallet | 13,000.00 | — |
| 2. Buys 10,000 SMS units at its deal of KES 0.80 | Main wallet | SMS service wallet | 8,000.00 | 10,000 added, lot A at 80 cents each |
| 3. Sends a 400-SMS campaign at 1 unit per SMS | No journal entry; a hold reserves the units | — | 320.00 held | 400 held |
| 4. Settlement: 380 delivered, 20 failed (not billable) | SMS service wallet 304.00 | Revenue (SMS) 262.07 and VAT payable 41.93 | 304.00 | 380 used from lot A, 20 released |
| 5. New deal of KES 0.50 from 1 Nov; buys 10,000 more | Main wallet | SMS service wallet | 5,000.00 | 10,000 added, lot B at 50 cents; lot A's 9,620 keep 80 cents and are used first |

Buying tokens (steps 2 and 5) carries no VAT, because it only moves the client's own money; VAT is charged when units are used (step 4), on the price of the lot they came from. If a country's prices are set to exclude tax, step 4 debits 352.64: 304.00 for usage plus 48.64 VAT.

**Why it is built this way**

- **Holds are not journal entries.** A hold only raises held\_minor, and the journal is touched once per wallet per settlement window, when delivered usage is posted as one usage transaction. Per-message detail stays in ClickHouse, tagged with the batch ID. This keeps the journal at millions of rows a year instead of billions. Payout fees settle the same way, because the payout itself leaves from the client's own shortcode. Airtime, data and bill purchases are the exception: each posts its own transaction, because VASPRO pays a provider for each one.
- **Prices are configuration, per client.** A list price, a volume tier or a negotiated deal is a `token_prices` row with start and end dates, approved by a second staff member. The price is found when tokens are bought and locked in the lot. Usage draws from the oldest lot first, so revenue and VAT are always calculated on the price actually paid, and a new deal never changes units already bought.
- **Allocation is final.** No transaction type moves tokens back to the main wallet. Only an approved reversal can claw back unused tokens, for fraud, a chargeback or closing an account.
- **Fractional tokens are allowed** (`numeric(18,6)`), so a rate card can use part of a unit and a price can carry fractions of a cent.
- **Proof of correctness:** each night the job rebuilds every balance from the entries. Any difference, or any transaction that does not balance, raises a P1 incident through the alerting engine.

**Events**

| Event | When |
| --- | --- |
| `wallet.credited` | A top-up or refund lands in the main wallet. Carries `rail`, the provider-clearing account it draws on, when there is one (task 5.6) |
| `tokens.purchased` | Main wallet to service wallet, manual or auto-buy |
| `wallet.low_balance`, `wallet.empty` | A service wallet's available tokens fell below its low-balance level, or a hold was refused for tokens or they reached 0 (task 11.7; they replace the draft's `tokens.low` and `tokens.depleted`). Client-facing, with the environment, service code and tokens available; each at most once an hour per wallet, `wallet.low_balance` only on the crossing |
| `uncollected_charge.changed` | An uncollected charge recorded, collected, or a write-off requested, written off or rejected (task 11.7; internal) |
| `usage.posted` | A settlement batch posted, with tokens used and VAT |
| `refund.posted` | Tokens or money returned with a reason code |
| `reversal.requested`, `reversal.approved`, `reversal.posted`, `reversal.paid_back` | Reversal lifecycle (design doc 4.3) |
| `autobuy.triggered` | An auto-buy rule ran |

**From v3**

| v3 table or column | v4 | Notes |
| --- | --- | --- |
| `client_balance.balance` | Main wallet | Opening balance posted as one `migration` transaction per client, against VASPRO's `migration_clearing` (OQ-21, ADR 0011) |
| `client_balance.bonus`, `client_app_bonus` | Bonus account | Money, usable on any service unless restricted (OQ-21; system design §4.2's "bonus tokens" wording is superseded) |
| `client_balance.subscription_balance` | `revenue_share_payable` | Assumed to be premium subscription revenue owed to the client; to confirm |
| `client_balance.alert_threshold` | Client alert rule (Monitoring, Part 4) | Not ledger data |
| `user_balance.commissions` | `commission_payable` | Reseller and agent commissions |
| `transactions` (reference types 1 to 30) | `ledger.v3_history` | v3 history is imported read-only, with the v3 reference kept, into its own table, never journal entries (OQ-21, ADR 0011: entries would count it twice alongside the opening balance). Balances are checked against v3 totals before cut-over |
| `client_services.unit_cost`, `discount` | `token_prices` with `tenant_id` set | Each client's current SMS price (unit\_cost less discount) becomes its negotiated deal from cut-over |
| `manual_payments` | `topup` transactions with `created_by` | v4 adds maker-checker for manual loads |
| `invoices`, `invoice_status`, `mpesa_transactions` | Billing and Payments (Part 2) |  |

## 6. Billing and invoicing (billing)

Billing turns everything recurring into one invoice per client per cycle, issues the monthly usage invoice from the ledger's usage postings, and chases what is unpaid. It owns the register of billable assets the billing run reads, so a new or released code is billed correctly without anyone touching it. It holds no balances: every payment it records points to a ledger transaction.

&#91;embedded content: billing schema · 14 tables\]

```sql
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
  -- Additions (OQ-45):
  -- task 9.8: queued only while active; the invoice named exactly while queued or suspended for it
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
  etims_invoice_no    bigint,                  -- task 9.10a: its number on VASPRO's eTIMS device
  etims_receipt       jsonb,                   -- task 9.10a: KRA's receipt
  etims_first_attempt_at timestamptz,          -- task 9.10a: 24 hours from here, it fails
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
  CHECK (paid_minor >= 0 AND credited_minor >= 0)
);
CREATE INDEX invoices_tenant ON billing.invoices (tenant_id, issued_at DESC);
CREATE INDEX invoices_open ON billing.invoices (due_at) WHERE status IN ('issued', 'partially_paid', 'overdue');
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
  etims_invoice_no    bigint,                  -- task 9.10a: its number on VASPRO's eTIMS device
  etims_receipt       jsonb,                   -- task 9.10a: KRA's receipt
  etims_first_attempt_at timestamptz,          -- task 9.10a: 24 hours from here, it fails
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
  CHECK (ledger_transaction_id IS NULL OR status = 'issued')                       -- task 9.9: posted once issued
);
CREATE INDEX credit_notes_pending ON billing.credit_notes (created_at) WHERE status = 'pending_approval';  -- task 9.9: staff's queue

CREATE TABLE billing.credit_note_lines (         -- task 9.9: what a credit note credits, line by line (eTIMS reports it by item)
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
  -- OQ-45: queued_for_staff when the pack doesn't suspend automatically. Task 9.8: superseded,
  -- no_assets, skipped_void.
  outcome             text CHECK (outcome IN ('sent', 'skipped_paid', 'skipped_void', 'superseded', 'queued_for_staff',
                        'suspended', 'no_assets', 'failed')),
  UNIQUE (invoice_id, step),
  FOREIGN KEY (invoice_id, tenant_id) REFERENCES billing.invoices (id, tenant_id),  -- OQ-45
  CHECK ((done_at IS NULL) = (outcome IS NULL)),                                   -- OQ-45
  CHECK (outcome NOT IN ('queued_for_staff', 'suspended', 'no_assets') OR step = 'suspend_assets')  -- task 9.8
);
CREATE INDEX dunning_due ON billing.dunning_steps (scheduled_for) WHERE done_at IS NULL;

CREATE TABLE billing.etims_devices (            -- task 9.10a: VASPRO's eTIMS device (OSCU) per country
  country_code        char(2) PRIMARY KEY,
  tin                 text NOT NULL CHECK (tin ~ '^[A-Z][0-9]{9}[A-Z]$'),   -- VASPRO's KRA PIN
  branch_id           text NOT NULL CHECK (branch_id ~ '^[0-9]{2}$'),
  device_serial       text NOT NULL CHECK (length(device_serial) BETWEEN 1 AND 100),
  cmc_key_ciphertext  bytea NOT NULL,          -- KRA's communication key, sealed; never logged or returned
  kms_key_id          text NOT NULL,
  sdc_id              text,
  mrc_no              text,
  next_invoice_no     bigint NOT NULL DEFAULT 1 CHECK (next_invoice_no >= 1),   -- one sequence for invoices and credit notes
  initialized_by      uuid NOT NULL,
  initialized_at      timestamptz NOT NULL,
  version             bigint NOT NULL DEFAULT 0
);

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
```

**How each invoice kind touches the ledger**

| Invoice kind | On issue | On payment |
| --- | --- | --- |
| Recurring: codes, shortcodes, sender IDs, plans | Debit receivable; credit revenue for the service and VAT payable. For rentals the invoice is the tax point | Debit main wallet (auto-pay) or provider clearing (Pay now); credit receivable |
| One-off: setup fees, approved applications | As recurring | As recurring |
| Usage (monthly) | No posting: revenue and VAT were posted at each settlement. It is the tax document for tokens already used, so it is issued as paid | None |
| Top-up request (recurring top-up) | No posting and no VAT: a request to pay, not a tax invoice, because VAT is charged on use | Debit provider clearing; credit main wallet, like any top-up |
| Void (OQ-45) | Only while nothing is paid: the opposite of the issue posting, type `reversal` with `reverses_id` the issue, key `invoice_void:<invoice>` | None |
| Credit note (OQ-45) | Debit revenue and VAT payable; credit receivable for the unpaid part (`receivable_minor`), then the main wallet for any part already paid (`wallet_credit_minor`), key `credit_note:<id>` | None; money going back out of the wallet is a ledger reversal (§5) |

The issue posting is a new ledger transaction type, **`invoice`** (OQ-45; Dr receivable, Cr revenue and VAT payable, key `invoice:<invoice>`). Revenue goes to the revenue account of the line's `revenue_code`: `ussd` for USSD codes, shared channels and extension ranges, `shortcode`, `sender_id`, and `plan` for plans (the last three new revenue codes, not accounts' services). A payment is type `invoice_payment`: from the main wallet `invoice_payment:wallet:<invoice>`, by Pay now or card `invoice_payment:<intent>` (payments posts it, Dr provider clearing, Cr receivable). Every posting is made after billing's own transaction commits, with a sweeper retrying what the ledger missed (as payments does, §7).

**Why it is built this way**

- **A rerun cannot double-bill.** Each invoice has a source\_key such as recurring:2026-11 that is unique per client, and the exclusion constraint on invoice\_lines stops an asset or plan being billed twice for any part of a period (OQ-47).
- **The register drives billing.** Applications (Part 3) creates the billable\_assets row when the client pays for an approved code and it goes live. Releasing the code ends it. An asset added mid-cycle is prorated on its first invoice (proposal from revision 2).
- **Suspension is per asset.** The last dunning step suspends only the unpaid assets and emits asset.suspended, so USSD and Messaging stop serving those codes. Payment reactivates them at once.
- **Issued invoices are never edited.** Corrections are credit notes with maker-checker. An invoice can be voided only before any payment and before KRA has accepted it.
- **Gapless numbering.** number\_series is locked inside the issuing transaction. KRA's own eTIMS number is stored next to VASPRO's, and failed submissions retry from etims\_submissions.
- **Usage accruals come from events.** Billing consumes the ledger's usage.posted events and records each event ID in processed\_events, so a redelivered event is never counted twice.
- **Pay now links** carry a random token. Only its hash is stored, and the link stops working once the invoice is paid, voided or expired.

**Phase 9 additions (OQ-45)**

- **Billing profiles** are created from accounts' `tenant.created`: country from the event; currency and time zone from the country's pack; billing name the display name; billing day 1; billing email the account's `billing_email` when set, otherwise the email of the user who created the account (identity). Postpaid mode and credit limits are stored, not acted on (OQ-46).
- **Live only.** Sandbox money (XTS, §12) is never billed: `usage.posted` events in sandbox are recorded as processed and ignored.
- **The cycle.** A client is due when its local date reaches `next_bill_on`. Its recurring invoice for a cycle has `source_key` `recurring:<cycle start>` (the cycle's first day, `YYYY-MM-DD`), so a change of billing day starts a new key instead of colliding with the old one; the usage invoice is `usage:<YYYY-MM>` in the client's zone. Proration is daily (OD-09, OQ-48): a part-period is charged price × its days ÷ the days of the cycle it falls in (a yearly item's, the days of its item-year), rounded half up once on the price as quoted, then taxed as a whole line; the line's `proration` is that share to six places, for display. **Billed in advance (OQ-47):** an item is due on a cycle's invoice when its `next_bill_on` is on or before the cycle's start, so one that starts or falls due mid-cycle waits for the next cycle's invoice; a monthly item is billed in periods ending on billing days up to the cycle's end (a part-period first when out of step, then whole ones, missed cycles each their own line); a yearly item a year at a time from its own date; a released item up to `released_on`; suspended assets are still billed. Recurring top-ups go on their own `topup_request` invoice, `topup:<cycle start>`. When the cycle's invoice is no longer a draft, due items wait for the next cycle's invoice; a period already billed is skipped and logged.
- **The run** claims `billing_runs.run_date` (the UTC date) at `BILLING_RUN_AT`; a run still `running` an hour after it started is taken over. Each client is billed in its own transaction under an advisory lock, and one client's failure is recorded in `errors` without stopping the others; a rerun bills only what's left, since invoices and lines are unique.
- **Numbers:** `number_series` is seeded from each pack's prefixes (`VKE-INV-`, `VKE-CN-`, and `VKE-TR-` for top-up requests, which aren't tax documents and so have their own series, OQ-48), numbers zero-padded to six digits. A pack's new prefix applies to the next number. **The run issues what it bills at once**, numbered in the client's transaction (OQ-48).
- **Issued, pending eTIMS.** In a country whose pack says `etims`, an issued invoice or credit note has `etims_status = 'pending'` and goes to the client (email and PDF) only once KRA accepts it, carrying KRA's number, signature and QR code. Submissions retry with backoff (`etims_next_attempt_at`), and staff are alerted after repeated failures. Usage invoices and credit notes go through it too. **An invoice's due date is set when it's delivered** (delivery plus the pack's payment terms), so nobody is chased for an invoice they haven't received. A line whose revenue code has no item code in the pack stops the submission.
- **Usage invoices** are `paid` for what settled from wallets; any VAT left in the receivable (tax-exclusive pricing, §5) makes the invoice `partially_paid`, and dunning chases that part.
- **Voiding** is allowed only while nothing is paid and before KRA has accepted it; after any payment, a credit note.
- **Usage invoices as built (task 9.5, your answers of 7 Dec):** billing consumes `ledger.usage.posted` (durable `billing-usage`, then `billing.dead_letter.usage`). A batch counts in the month of its `window_start` in the client's zone, once (the inbox); its revenue, VAT, tokens, events and the VAT left in the receivable add to `usage_accruals`. Sandbox events are recorded and ignored; no profile yet, or another currency, is retried. **A batch for a month already invoiced goes to the next month not yet invoiced**, logged with its batch ID (the posting, and so the tax point, was at settlement). The daily run issues a month's invoice **from the 2nd of the next month** in the client's zone, under the client's lock: one line per service (`"SMS usage, November 2026"`, the tokens as the quantity, the line's net as its unit price since tokens are priced by lot), from the invoice series, eTIMS as the pack says, `paid_minor` the total less the receivable, so `paid` (with `paid_at`) or `partially_paid`. **No `invoice_payments` rows:** the settlements were the payments; a later payment of the receivable part gets one (9.7). A month with no usage gets no invoice.
- **Paying from the main wallet as built (task 9.7-1, your answers of 7 Dec):** all or nothing, the invoice's whole balance, key `invoice_payment:wallet:<invoice>` (one per invoice: the wallet never pays one twice), Dr main wallet, Cr receivable; the ledger's BAL-4001 writes nothing. **Auto-pay** tries once (`invoices.auto_pay_attempted_at`), when a rental invoice's issue posting is in (or a usage invoice is issued with VAT still owed), for a profile with `auto_pay` and `main_wallet` among its sources; a wallet that can't pay it all leaves the invoice for Pay now, and dunning (9.8) retries. Never a top-up request. **By hand**, `payInvoiceFromWallet` (billing:manage, no step-up), posting a rental invoice's issue first if the sweeper hasn't. Each payment is an `invoice_payments` row (`auto_pay_wallet` or `wallet`, the ledger's transaction) under the invoice's lock, with `invoice.paid` or `invoice.partially_paid`. Clients read their invoices (`listInvoices`, `getInvoice`): lines, payments and what's still owed.
- **Pay now as built (task 9.7-2, your answers of 7 Dec):** a link is 32 random bytes (base64url), only its SHA-256 in `pay_links`; **one active link per invoice** (`pay_links_one_active`; a new one revokes the old); it lives 30 days, stops when the invoice is paid (links marked `used`) or voided (`revoked`). Clients make one with `createInvoicePayLink` (billing:manage; the stored idempotency answer holds its URL as null, OQ-24); 9.10's email will too. **Billing's first gRPC API**, `ResolvePayLink` (proto/billing/v1, `BILLING_GRPC_ADDR`), answers payments' page as `billing_system`: the invoice in full while live, only its state otherwise (unknown, paid, void, expired, revoked), and stamps `last_opened_at`. **Payments' page** `/pay/i/{token}` and its public API (`/v1/payments/invoice-checkout/{token}`) push STK for **the balance rounded up to whole shillings** (your answer of 7 Dec; the page says so), 5 attempts a link; the intent has purpose `invoice`, the invoice and what it credits (`payment_intents.credits`). Payments posts it after commit keyed `invoice_payment:<intent>`, referenced by the collection notice: Dr provider clearing, Cr receivable (type `invoice_payment`), or Cr main wallet for a top-up request (type `topup`); once that's recorded it writes **`invoice_payment.posted`** (internal) in the same transaction. Billing consumes it (`billing-payments`, then `billing.dead_letter.payments`) once through its inbox, under the invoice's lock: what was owed is applied as a `pay_now` payment with the intent and the ledger's transaction; **an excess (the rounding, or a payment landing after a void) goes from the receivable to the main wallet**, type `adjustment`, key `invoice_overpayment:<intent>`, logged. **Not handled:** an STK payment whose C2B confirmation arrives first is credited to the main wallet as a top-up (4.5's rule), not to the invoice.
- **Auto-pay by card as built (task 9.7b-1):** the profile's sources are tried in order; `card` names its saved card (`auto_pay_card_id`, given with the sources, exactly when they include card; checked as the account's own active card by payments when it charges). When the wallet can't pay it all (or isn't a source), billing writes **`card_charge.requested`** (internal) with the balance and what it credits, and marks the invoice tried, in one transaction; payments charges the card, merchant-initiated, **once per invoice** (key `auto_pay_card:<invoice>`), and answers with `invoice_payment.posted` (`source` **`auto_pay_card`**) when it's paid; a declined, removed, expired or foreign card answers nothing, leaving the invoice to Pay now. **A top-up request is auto-paid by card only**, never from the wallet it fills.
- **Postings as built (task 9.6, your answers of 7 Dec):** the run posts each issued rental invoice once it commits, and a sweeper (`BILLING_POST_INTERVAL`, every replica) posts what the ledger missed, finding invoices as `billing_system` and recording each posting in the client's transaction (`ledger_transaction_id`, then `void_transaction_id`, each once). Revenue lines are summed per revenue code, VAT per tax code (the ledger's `entries.tax_code`). Usage invoices and top-up requests are never posted. **Voiding is staff only**, with step-up and a reason (`voided_by`, a CHECK ties it to the status), no maker-checker; a paid, credited, KRA-accepted or already void invoice is VAL-4014. The void posting names what it reverses (`PostTransaction.reverses_transaction_id`), and **the ledger checks** it is the client's own `invoice` posting, not yet reversed, and that the lines are its exact mirror. An invoice voided before its issue was posted gets both postings, the issue first; `void_transaction_id` needs `ledger_transaction_id` (a CHECK).
- **Credit notes** are raised by one staff member and approved by another with step-up (§5's reversal rules); never more than the invoice's total less what's already credited.
- **Delivery as built (task 9.10b, your answers of 7 Dec):** a sweep on every replica (`BILLING_DELIVERY_INTERVAL`) takes each issued invoice (not void) and issued credit note not yet delivered whose eTIMS status is accepted or not required, oldest first, and **under the document's lock** (`FOR UPDATE SKIP LOCKED`, so two sweeps never both send it): renders its page (one self-contained HTML page: VASPRO as seller, its KRA PIN from the eTIMS device; the buyer as billed at issue; the lines with their periods; net, VAT and total; for an invoice, what's paid, credited and owed; **KRA's control-unit number, receipt, internal data and signature, and a QR code of KRA's verification link**, provisional), has **Gotenberg** turn it into a PDF, **stores it sealed** (Envelope, key `billing-documents`) in object storage at `invoices/<tenant>/<id>.pdf` or `credit-notes/<tenant>/<id>.pdf` (`pdf_object_key`; tax records, no expiry), and **emails it** to the billing email, the PDF attached and, for an invoice still owed, **a fresh Pay now link** (the old one revoked). Only then is it **delivered**: an invoice **falls due its client's payment terms on** (the pack's, copied to the profile; KE 7 days) in the client's zone, which is what starts dunning; **`invoice.issued`** or **`credit_note.issued`** goes out in the same transaction. A render, storage or email that fails rolls it all back (no link, due date or event) and the next sweep tries again, with an alert (`billing_delivery_failed`); a commit failing after the email could send it twice (rare). Titles: a tax invoice once KRA accepted it, else an invoice; a credit note; **a top-up request, never a tax document**. Clients download a delivered document's PDF (`getInvoicePdf`, `getCreditNotePdf`, billing:read). **To confirm:** KRA's verification link's form, VASPRO's legal name (`BILLING_SELLER_NAME`), and finance's sign-off of sample PDFs (the exit gate).
- **eTIMS as built (task 9.10a, your answers of 7 Dec), provisional:** KRA's **OSCU** API, built from KRA's specification and tested against a fake speaking it; a nightly job tries KRA's sandbox once its secrets exist (Phase 9's exit gate). **VASPRO's device per country** (`billing.etims_devices`: its KRA PIN, branch, serial and KRA's communication key, sealed with Envelope under `billing-etims-devices`), initialised by staff with `vaspro billing etims-init` (initialising again keeps its numbers). **Its invoice numbers are one gapless sequence across invoices and credit notes**, taken once per document under the device's lock and kept on the document (`etims_invoice_no`), so a retry resends the same sale. A sweep (`BILLING_ETIMS_INTERVAL`, every replica) submits each rental, one-off and usage invoice and credit note whose `etims_status` is pending and whose next attempt is due: **an invoice as a sale, a credit note as a refund naming its invoice's number** (once the invoice is accepted; until then it waits 5 minutes at a time); items carry the pack's item code per revenue line, KRA's tax type (B 16%, E 8%, C 0%) and the line with its VAT as KRA's taxable amount; the buyer's PIN from the invoice's bill-to when there is one. **Accepted:** KRA's number (`<control unit>/<receipt>`), signature and receipt (`etims_receipt`), kept for the PDF (9.10b). **KRA refusing it, or a line whose revenue code has no item code,** marks it `failed` with an alert (`billing_etims_failed`) for staff. **No answer** (down, a timeout, or KRA's 999) is tried again after 1, 5 and 15 minutes, then hourly, and fails 24 hours after the first attempt. A country with no device waits an hour at a time (`billing_etims_no_device`). Every attempt is in `etims_submissions` (the request without the key, KRA's answer, the outcome). Staff list failures and resubmit one with a fresh step-up. Accepted documents keep KRA's number, signature, receipt and the device number (CHECKs). **To confirm against KRA:** the item classification code (the pack's code is sent as both item and classification code), KRA's answer to a sale number used twice, the payment type (07) and refund reason (06) sent, and how KRA rounds tax per item.
- **Credit notes as built (task 9.9, your answers of 7 Dec):** raised by staff with a fresh step-up and a reason, **by invoice line** (its number and the net credited; **its VAT the line's own share, rounded half up, and all of what's left of a line's net taking all of what's left of its VAT**), at most what's left of each line once issued and pending notes are counted, under the invoice's lock: a rental, one-off or usage invoice, issued and not void, **never a top-up request** (VAL-4014; over what's left VAL-4034). **Approved** by another staff member with a fresh step-up (the maker VAL-4013), **at or above the pack's `ledger.reversal_finance_lead_minor` only by a finance lead** (none set: always; AUTH-4026); rejected with a reason. At approval, under the invoice's lock: checked again against issued notes; numbered from the credit note series; eTIMS pending as the pack says; **split: what's still owed first (`receivable_minor`), the rest back to the main wallet (`wallet_credit_minor`)**; the invoice's `credited_minor` takes the whole credit and `paid_minor` drops by the wallet's part, so paid and credited never pass the total; **an invoice left owing nothing is `paid`**, its links used and dunning's holds released. **Posted after commit** (and by the posting sweeper), type `refund`, key `credit_note:<id>`: Dr revenue per revenue code and tax payable per tax code, Cr receivable, Cr main wallet; a rental invoice's credit waits for its issue posting. Staff list notes by status across clients; clients read their issued notes and see them on the invoice; `credit_note.issued` goes with delivery (9.10). Money leaving the wallet is a ledger reversal.
- **Dunning as built (task 9.8, your answers of 7 Dec):** a sweep on every replica (`BILLING_DUNNING_INTERVAL`, 5 minutes) gives each open rental, one-off or usage invoice **with a due date** (set at delivery, 9.10) its steps from its pack's days, **each at 09:00 in the client's zone on its day**, and **`overdue` at the start of the day after the due date** (the status, and `invoice.overdue` to the client). **Top-up requests aren't chased.** Each invoice's due steps run in its client's transaction under its lock, once: a paid or void invoice's steps are `skipped_paid` or `skipped_void`; of reminders due at once only the latest is sent, earlier ones `superseded`. **Reminders** go to the billing email (SMTP, `BILLING_SMTP_ADDR`, `BILLING_EMAIL_FROM`) with what's owed, the due date in the client's zone and **a fresh Pay now link** (revoking the last; only its hash is kept), at most once: the step is claimed in the transaction and a failed email is recorded `failed`, not sent again. **Auto-pay is tried again** at the due date's and the final notice's steps, before the email: the main wallet, then the saved card (`card_charge.requested` gains `attempt`, the step; payments charges once per invoice and attempt, `auto_pay_card:<invoice>:<step>`). **The suspension step** takes the unreleased assets the invoice bills that nothing holds yet; an invoice with none is `no_assets`. **An asset names the invoice holding it** (`suspension_invoice_id`) while queued or suspended. **Paying (any route) or voiding the invoice releases its holds at once:** another open invoice past its suspension step that bills the asset holds it instead; otherwise it leaves the queue, or is reactivated with `asset.reactivated`. **Staff** read the queue across clients (oldest first, with the invoice's number and balance) and confirm (`asset.suspended`, naming them) or dismiss each asset, with a fresh step-up and a reason, in an audit line; an asset not queued is **VAL-4033**.
- **Suspension queue.** At the `suspend_assets` step, a country whose pack has `auto_suspend` false puts each unpaid asset of the invoice in staff's due-for-suspension queue (`suspension_due_at`, `suspension_invoice_id`, outcome `queued_for_staff`) and emits `asset.due_for_suspension`; a staff member confirms the suspension. With `auto_suspend` true the asset is suspended at once. Paying the invoice clears the queue entry or reactivates the asset at once.
- **Auto-pay** tries the main wallet, all or nothing, then a saved card (`card` in the profile's sources with `auto_pay_card_id`, task 9.7b); a recurring top-up's request is never paid from the wallet. Anything auto-pay can't pay falls back to the Pay now email.
- **Another service's one-off invoices (task 10.5, OQ-54):** applications asks billing over gRPC (`IssueSourceInvoice`) for an approved code's setup fee: a `one_off` invoice under source key `application_item:<item>`, once per key (a second call answers the first's), one line with the code's revenue code and VAT as the pack says, numbered from the invoice series, eTIMS as the pack says, **with its own payment terms** (`invoices.payment_terms_days`, the pack's payment window): delivery takes its due date from them instead of the profile's. An account with no billing profile is refused (retried by the caller). **One-off invoices are posted like rental invoices** (`domain.Posted`: the issue posting, the sweeper, a wallet payment posting the issue first, auto-pay and a credit note waiting for the issue posting). **A lapse** (`CreditSourceInvoice`): an unpaid source invoice is cleared by **a full credit note billing raises and issues itself** (`credit_notes.raised_by = 'lapse'`: no maker or checker, never approved or rejected), numbered, sent to eTIMS as a refund and posted like any credit note; once anything is paid it's refused; a second call answers the first's note. **Billing's `asset.*` events carry `source_type` and `source_id`**, so a producer finds its record.
- **The asset register** is fed by `billable_asset.activated` and `billable_asset.released` (with `asset_type`), which Applications and USSD will publish on their own streams (`applications.billable_asset.*`, `ussd.billable_asset.*`; billing waits for them), and by a staff route until they exist (step-up, `source_type = staff`, an audit line; OQ-50). Each event applies once; an activation for an account with no billing profile yet, or a fee in another currency, is retried and then dead-lettered (`billing.dead_letter.assets`). A fee is fixed at activation: a new fee is a release and a new activation. A release is on or after billing started; the run never bills after `released_on`, and a period already billed isn't credited automatically (a credit note, 9.9). Clients read their register.
- **Plans** are billed; granting a plan's included tokens is deferred, and no plan with included tokens is sold until it exists (staff can't enter one).
- **Plans by maker-checker (OQ-49):** a version is entered pending by one staff member and approved or rejected by another with step-up; two active versions of one code never overlap (an exclusion constraint), so a new price waits for the old version to end. Clients see the active versions in force for their country. **Existing subscriptions keep their version** until staff move them; new ones take the version in force.
- **Subscriptions (OQ-49):** a plan is billed in advance from the day it's taken (its first invoice carries that part-cycle); a **recurring top-up is billed whole, once per cycle, for the current cycle only**, never prorated, from the next billing day, more than 0 and at most the country's API top-up maximum. Only recurring top-ups pause; a resumed one is requested from the next billing day. Cancelling stops billing; nothing already billed is refunded (a credit note is staff's).
- **Profiles' changes:** the billing email and auto-pay need a fresh step-up (they redirect invoices or money); the billing day, name, tax PIN and address don't. A new billing day applies from the next cycle.

**Events**

| Event | When |
| --- | --- |
| invoice.issued | Numbered, accepted by eTIMS where required, stored as PDF and sent to the client |
| invoice.paid, invoice.partially\_paid | A payment is allocated |
| invoice.overdue | Unpaid after the due date |
| invoice.voided | Voided before any payment |
| credit\_note.issued | Issued, and accepted by eTIMS in Kenya |
| asset.billing\_started, asset.released | An asset enters or leaves the register |
| asset.suspended, asset.reactivated | Dunning suspension, and payment |
| asset.due\_for\_suspension | Internal (OQ-45): put in staff's queue; not sent to clients |
| billing.run\_completed | The daily run finished, with counts and errors |

Billing consumes `tenant.created` from accounts, `usage.posted` and `reversal.posted` from the ledger, `billable_asset.activated` and `billable_asset.released` from Applications and USSD (OQ-45, replacing `application.paid`), and `payment_intent.succeeded` from Payments.

**From v3**

| v3 table or column | v4 | Notes |
| --- | --- | --- |
| invoices (description, amount, balance, quantity, status, service\_id, payment\_id, completed\_on) | invoices plus one invoice\_lines row each | Open v3 invoices come across with their unpaid balance; paid ones as read-only history. v3 invoices carry no tax lines, so imported ones are marked as pre-v4. **Task 9.11, designed in ADR 0017** (built with the export; the columns to confirm, OQ-52): kind `one_off`, number `V3-<id>`, source key `v3:<id>`, eTIMS not required, a line of item type `v3` with its revenue code and no tax code; an open balance posted Dr receivable, Cr `migration_clearing`, due at cut-over plus payment terms; delivery and posting skip pre-v4 invoices; voiding refused (credit notes post to `migration_clearing`); post-paid clients refused until OQ-46 |
| invoice\_status | v3\_invoice\_payments (ADR 0017) | One row per v3 payment reference; not `invoice_payments`, which needs a v4 ledger transaction |
| client\_billingmode | billing\_profiles.mode | Prepaid or postpaid |
| Code and sender ID fees charged through transactions (reference types 5 and 6) | billable\_assets | Created during the Applications migration (Part 3) for every live code |

## 7. Payments (payments)

Payments drives the rails for clients, but the money moves between the client's own accounts and their customers: collections land in the client's paybill or till, and payouts leave from the client's own B2C or B2B shortcode (decided 12 Oct). So this schema holds records, credentials and reconciliation, not balances. Only two flows touch VASPRO's ledger: top-ups and Pay now payments into VASPRO's own paybill, and VASPRO's fee on each payout. Airtime, data and bills are VASPRO's own products and draw on the client's airtime wallet.

&#91;embedded content: payments schema · 15 tables\]

```sql
CREATE SCHEMA payments;

CREATE TABLE payments.rails (                    -- global; mirrors the country pack
  code                text PRIMARY KEY,        -- mpesa_ke, airtel_money_ke, mpesa_tz, mtn_momo_ug ...
  country_code        char(2),
  kind                text NOT NULL CHECK (kind IN ('mobile_money', 'card', 'bank', 'aggregator', 'value_provider')),
  capabilities        text[] NOT NULL,         -- stk, c2b, b2c, b2b, reversal, status_query, balance_query, name_check
  status              text NOT NULL CHECK (status IN ('live', 'paused', 'retired'))
);

CREATE TABLE payments.rail_accounts (            -- a paybill, till or payout shortcode: the client's, or VASPRO's own
  id                  uuid PRIMARY KEY,
  tenant_id           uuid,                    -- null for VASPRO's top-up paybill
  rail_code           text NOT NULL REFERENCES payments.rails (code),
  account_type        text NOT NULL CHECK (account_type IN ('paybill', 'till', 'b2c_shortcode',
                        'b2b_shortcode', 'bank_account', 'merchant')),
  number              text NOT NULL,           -- shortcode or till; bank accounts masked
  store_number        text,                    -- the till's head office, for buy-goods STK
  display_name        text NOT NULL,           -- organisation name registered on the rail
  uses                text[] NOT NULL,         -- collections, payouts, vaspro_topups
  status              text NOT NULL CHECK (status IN ('pending_verification', 'active', 'suspended', 'removed')),
  c2b_registered_at   timestamptz,             -- confirmation URL registered with the rail
  verified_at         timestamptz,             -- a test call with the stored credentials succeeded
  last_balance_minor  bigint,                  -- from the rail's balance query
  balance_checked_at  timestamptz,
  low_balance_minor   bigint,                  -- the client's alert level for payouts
  created_by          uuid,
  created_at          timestamptz NOT NULL DEFAULT now(),
  version             bigint NOT NULL DEFAULT 0,
  UNIQUE (rail_code, account_type, number)
);

CREATE TABLE payments.rail_credentials (         -- KMS envelope-encrypted; never logged or returned by any API
  id                  uuid PRIMARY KEY,
  rail_account_id     uuid NOT NULL REFERENCES payments.rail_accounts (id),
  tenant_id           uuid,
  kind                text NOT NULL CHECK (kind IN ('app_key', 'app_secret', 'passkey',
                        'initiator_name', 'initiator_password', 'api_key', 'certificate',
                        -- task 9.7b-2: the card providers' merchant credentials
                        'secret_key', 'consumer_key', 'consumer_secret', 'ipn_id', 'company_token', 'service_type')),
  ciphertext          bytea NOT NULL,
  kms_key_id          text NOT NULL,
  fingerprint         bytea NOT NULL,          -- keyed hash, to compare without decrypting
  status              text NOT NULL CHECK (status IN ('active', 'retired')),
  created_by          uuid NOT NULL,
  created_at          timestamptz NOT NULL DEFAULT now(),
  retired_at          timestamptz
);
CREATE UNIQUE INDEX rail_credentials_active ON payments.rail_credentials (rail_account_id, kind)
  WHERE status = 'active';
-- Rail access tokens are cached in Redis until they expire, never stored here.

CREATE TYPE payments.intent_purpose AS ENUM ('wallet_topup', 'invoice', 'client_collection', 'payment_link');
CREATE TYPE payments.intent_status AS ENUM ('created', 'pending', 'succeeded', 'failed', 'expired', 'cancelled');

CREATE TABLE payments.payment_intents (          -- one attempt to collect: STK push, card or bank
  id                  uuid PRIMARY KEY,
  tenant_id           uuid NOT NULL,
  purpose             payments.intent_purpose NOT NULL,
  rail_account_id     uuid NOT NULL REFERENCES payments.rail_accounts (id),
                                               -- VASPRO's for top-ups and invoices; the client's for its own collections
  method              text NOT NULL CHECK (method IN ('stk_push', 'card', 'bank_transfer')),
  amount_minor        bigint NOT NULL CHECK (amount_minor > 0),
  currency            char(3) NOT NULL,
  payer_phone_e164    text,
  account_reference   text NOT NULL,
  invoice_id          uuid,                    -- Billing
  payment_link_id     uuid,
  status              payments.intent_status NOT NULL DEFAULT 'created',
  rail_request_id     text,                    -- e.g. CheckoutRequestID
  rail_receipt        text,                    -- e.g. the M-Pesa receipt
  result_code         text,                    -- the rail's own code
  error_code          text,                    -- PAY-...
  idempotency_key     text NOT NULL,
  expires_at          timestamptz NOT NULL,
  created_at          timestamptz NOT NULL DEFAULT now(),
  completed_at        timestamptz,
  UNIQUE (tenant_id, idempotency_key),
  UNIQUE (rail_account_id, rail_receipt)
);
CREATE INDEX payment_intents_pending ON payments.payment_intents (expires_at) WHERE status = 'pending';

CREATE TABLE payments.collection_notices (       -- each confirmation a rail sends for money received
  id                  uuid PRIMARY KEY,
  rail_account_id     uuid NOT NULL REFERENCES payments.rail_accounts (id),
  tenant_id           uuid,                    -- the account owner; null on VASPRO's paybill
  rail_receipt        text NOT NULL,
  transaction_type    text,                    -- PayBill, BuyGoods
  amount_minor        bigint NOT NULL,
  currency            char(3) NOT NULL,
  bill_ref            text,                    -- the account number the payer typed
  payer_phone_e164    text,                    -- personal data
  payer_name          text,                    -- personal data
  paid_at             timestamptz NOT NULL,
  account_balance_minor bigint,                -- balance the rail reports after this payment
  payment_intent_id   uuid,                    -- set when it completes an STK push
  match_status        text NOT NULL CHECK (match_status IN ('client_owned', 'matched', 'suspense', 'refunded')),
  matched_tenant_id   uuid,                    -- VASPRO's paybill: whose wallet it credited
  ledger_transaction_id uuid,                  -- VASPRO's paybill only
  raw                 jsonb NOT NULL,
  received_at         timestamptz NOT NULL DEFAULT now(),
  UNIQUE (rail_account_id, rail_receipt)       -- a repeated callback is ignored
);
CREATE INDEX collection_notices_tenant ON payments.collection_notices (tenant_id, paid_at DESC);
-- Partition by month when volume needs it; deduplication then moves to a small key table.

CREATE TABLE payments.payment_links (            -- the client's own pay pages for its customers
  id                  uuid PRIMARY KEY,
  tenant_id           uuid NOT NULL,
  rail_account_id     uuid NOT NULL REFERENCES payments.rail_accounts (id),
  token_hash          bytea NOT NULL UNIQUE,
  title               text NOT NULL,
  amount_minor        bigint,                  -- null lets the payer choose
  currency            char(3) NOT NULL,
  customer_ref        text,
  max_uses            int,
  use_count           int NOT NULL DEFAULT 0,
  status              text NOT NULL CHECK (status IN ('active', 'used_up', 'expired', 'disabled')),
  expires_at          timestamptz,
  created_by          uuid NOT NULL,
  created_at          timestamptz NOT NULL DEFAULT now()
);

CREATE TYPE payments.payout_kind AS ENUM ('b2c', 'b2b', 'bank', 'airtime', 'data', 'bill');
CREATE TYPE payments.payout_status AS ENUM ('awaiting_approval', 'approved', 'submitted',
  'pending_query', 'succeeded', 'failed', 'cancelled', 'reversed');

CREATE TABLE payments.payout_batches (
  id                  uuid PRIMARY KEY,
  tenant_id           uuid NOT NULL,
  rail_account_id     uuid REFERENCES payments.rail_accounts (id),   -- null for airtime, data and bills
  kind                payments.payout_kind NOT NULL,
  source              text NOT NULL CHECK (source IN ('api', 'file', 'dashboard')),
  file_object_key     text,
  row_count           int NOT NULL,
  valid_count         int NOT NULL DEFAULT 0,
  total_minor         bigint NOT NULL,
  currency            char(3) NOT NULL,
  fee_tokens          numeric(18,6) NOT NULL DEFAULT 0,
  status              text NOT NULL CHECK (status IN ('validating', 'awaiting_approval', 'approved',
                        'rejected', 'processing', 'completed', 'completed_with_failures', 'cancelled')),
  created_by          uuid NOT NULL,
  approved_by         uuid,
  approved_at         timestamptz,
  report_object_key   text,
  created_at          timestamptz NOT NULL DEFAULT now(),
  CHECK (approved_by IS NULL OR approved_by <> created_by)   -- maker-checker
);

CREATE TABLE payments.batch_row_errors (         -- problems shown to the client before approval
  batch_id            uuid NOT NULL REFERENCES payments.payout_batches (id),
  row_no              int NOT NULL,
  field               text NOT NULL DEFAULT '',
  error_code          text NOT NULL,           -- VAL-...
  message             text NOT NULL,
  PRIMARY KEY (batch_id, row_no, field, error_code)
);

CREATE TABLE payments.payouts (
  id                  uuid PRIMARY KEY,
  tenant_id           uuid NOT NULL,
  batch_id            uuid REFERENCES payments.payout_batches (id),
  row_no              int,                     -- position in the uploaded file
  rail_account_id     uuid REFERENCES payments.rail_accounts (id),   -- the client's shortcode it leaves from
  kind                payments.payout_kind NOT NULL,
  recipient_type      text NOT NULL CHECK (recipient_type IN ('msisdn', 'paybill', 'till',
                        'bank_account', 'meter', 'account')),
  recipient           text NOT NULL,           -- E.164 number, shortcode, account or meter
  recipient_account_ref text,                  -- the account number when paying a paybill
  provider_code       text,                    -- airtime, data and bills
  expected_name       text,
  returned_name       text,
  name_check          text CHECK (name_check IN ('match', 'mismatch', 'not_available')),
  amount_minor        bigint NOT NULL CHECK (amount_minor > 0),
  currency            char(3) NOT NULL,
  fee_tokens          numeric(18,6) NOT NULL DEFAULT 0,
  fee_hold_id         uuid,                    -- ledger hold on the payments token wallet
  value_hold_id       uuid,                    -- ledger hold on the airtime wallet; airtime, data and bills only
  status              payments.payout_status NOT NULL,
  idempotency_key     text NOT NULL,
  client_reference    text,
  narration           text,
  rail_request_id     text,                    -- e.g. ConversationID
  rail_receipt        text,
  result_code         text,
  error_code          text,                    -- PAY-...
  attempts            smallint NOT NULL DEFAULT 0,
  next_check_at       timestamptz,             -- when to query the rail before any retry
  submitted_at        timestamptz,
  completed_at        timestamptz,
  created_by          uuid,
  created_at          timestamptz NOT NULL DEFAULT now(),
  version             bigint NOT NULL DEFAULT 0,
  UNIQUE (tenant_id, idempotency_key),
  CHECK (kind IN ('airtime', 'data', 'bill') OR rail_account_id IS NOT NULL)
);
CREATE INDEX payouts_batch ON payments.payouts (batch_id, row_no);
CREATE INDEX payouts_to_check ON payments.payouts (next_check_at) WHERE status IN ('submitted', 'pending_query');
CREATE INDEX payouts_tenant ON payments.payouts (tenant_id, created_at DESC);

CREATE TABLE payments.payout_attempts (          -- every call to and from the rail, for support and disputes
  id                  bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  payout_id           uuid NOT NULL REFERENCES payments.payouts (id),
  attempt_no          smallint NOT NULL,
  call                text NOT NULL CHECK (call IN ('submit', 'status_query', 'result_callback',
                        'timeout_callback', 'reversal')),
  request             jsonb,                   -- credentials removed before saving
  response            jsonb,
  http_status         int,
  occurred_at         timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE payments.beneficiaries (            -- saved and allowlisted recipients
  id                  uuid PRIMARY KEY,
  tenant_id           uuid NOT NULL,
  recipient_type      text NOT NULL,
  recipient           text NOT NULL,
  account_ref         text,
  name                text NOT NULL,
  allowlisted         boolean NOT NULL DEFAULT false,
  added_by            uuid NOT NULL,
  approved_by         uuid,                    -- allowlisting is maker-checker too
  created_at          timestamptz NOT NULL DEFAULT now(),
  UNIQUE NULLS NOT DISTINCT (tenant_id, recipient_type, recipient, account_ref),
  CHECK (approved_by IS NULL OR approved_by <> added_by)
);

CREATE TABLE payments.statement_imports (
  id                  uuid PRIMARY KEY,
  rail_account_id     uuid NOT NULL REFERENCES payments.rail_accounts (id),
  tenant_id           uuid,
  period_start        timestamptz NOT NULL,
  period_end          timestamptz NOT NULL,
  source              text NOT NULL CHECK (source IN ('api', 'file')),
  object_key          text,
  line_count          int NOT NULL DEFAULT 0,
  status              text NOT NULL CHECK (status IN ('importing', 'matched', 'failed')),
  imported_at         timestamptz NOT NULL DEFAULT now(),
  UNIQUE (rail_account_id, period_start, period_end)
);

CREATE TABLE payments.statement_lines (
  id                  bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  import_id           uuid NOT NULL REFERENCES payments.statement_imports (id),
  rail_receipt        text NOT NULL,
  direction           char(1) NOT NULL CHECK (direction IN ('I', 'O')),   -- in, out
  amount_minor        bigint NOT NULL,
  charges_minor       bigint NOT NULL DEFAULT 0,   -- the rail's own fee, paid by the account holder
  occurred_at         timestamptz NOT NULL,
  matched_type        text,                    -- collection_notice, payment_intent, payout
  matched_id          uuid,
  match_status        text NOT NULL CHECK (match_status IN ('matched', 'unmatched', 'ignored'))
);
CREATE INDEX statement_lines_receipt ON payments.statement_lines (rail_receipt);

CREATE TABLE payments.recon_exceptions (
  id                  uuid PRIMARY KEY,
  tenant_id           uuid,
  rail_account_id     uuid NOT NULL REFERENCES payments.rail_accounts (id),
  kind                text NOT NULL CHECK (kind IN ('missing_in_vaspro', 'missing_on_rail',
                        'amount_mismatch', 'status_mismatch', 'duplicate')),
  statement_line_id   bigint REFERENCES payments.statement_lines (id),
  reference_type      text,
  reference_id        uuid,
  status              text NOT NULL CHECK (status IN ('open', 'resolved', 'written_off')),
  resolution          text,
  resolved_by         uuid,
  opened_at           timestamptz NOT NULL DEFAULT now(),
  resolved_at         timestamptz
);
CREATE INDEX recon_open ON payments.recon_exceptions (opened_at) WHERE status = 'open';

CREATE TABLE payments.provider_floats (          -- VASPRO's prepaid balance with each airtime and bills provider
  provider_code       text PRIMARY KEY,
  country_code        char(2) NOT NULL,
  currency            char(3) NOT NULL,
  balance_minor       bigint,
  low_level_minor     bigint NOT NULL,
  checked_at          timestamptz
);

-- Plus the shared outbox_events, idempotency_keys and processed_events tables.
```

> **Agreed for Phase 4 (11 Nov 2026, OQ-22), built from task 4.1.** Additions to the schema above:
> - **`payments.topup_accounts`** (`tenant_id`, `rail_account_id`, `account_number`, unique per rail account): each client's account number on VASPRO's paybill, 8 characters with 2 check characters.
> - **`payments.stk_callbacks`**: every STK result callback, unique by `CheckoutRequestID`, so a repeat is ignored even for a failure (which has no receipt), and one that arrives before the intent's `rail_request_id` is saved waits here until it is.
> - **`recon_exceptions.kind`** gains `ledger_mismatch`: a notice with no provider-clearing entry, or an entry with no notice.
> - **Roles:** NOLOGIN `payments_system` (rows with no tenant: VASPRO's paybill, its credentials, unmatched notices) and `payments_operations` (staff: suspense and reconciliation), both `WITH INHERIT FALSE`, used only through `WithRoleTx`.
> - **Callbacks** are checked by source (Safaricom's published ranges) and a path token, HMAC(secret, rail account ID), since Daraja doesn't sign them.
> - **Events** besides those below: `collection_notice.matched` (a staff match from suspense) and `recon.statement_imported`.
>
> **Built in task 4.1 (11 Nov 2026).** Phase 4's tables only; payment links, payouts, batches, beneficiaries and provider floats come with Phase 13. Further additions:
> - **CHECKs:** `rails.capabilities` within §7's list; `rail_accounts.uses` non-empty and within its three names, `vaspro_topups` only with no tenant, `active` only once `verified_at` is set; a credential is `retired` exactly when it has `retired_at`; an intent's currency is three capitals, an STK push has a phone, an invoice or link payment names it, `succeeded` has a receipt, `failed` an error code, a final status (`succeeded`, `failed`, `expired`, `cancelled`) exactly when `completed_at` is set, and it expires after it's created; a notice's amount is positive, a client's own collection is owned and unmatched, a match names its client, suspense has no client, and a notice is never both owned and matched; a statement period ends after it starts; statement lines have non-negative amounts and name what they matched exactly when matched; an exception is open exactly when it has no resolution, resolver or time.
> - **Indexes:** a unique `(rail_account_id, rail_request_id)` on intents, for callbacks; the suspense queue on notices; unapplied STK callbacks.
> - **Grants:** the service role `payments_service` updates only named columns (an intent's status and rail results, a notice's match and ledger posting, a credential's retirement, an account's verification and balance), so an amount, receipt, tenant or ciphertext is never rewritten, and deletes nothing but idempotency keys. `payments_operations` has no grant on credentials.
> - **RLS:** standard on intents and account numbers (with reads across tenants for `payments_system` and staff); `rail_accounts` like the ledger's accounts (a tenant reads its own and VASPRO's); credentials own-only, VASPRO's for `payments_system` alone; notices by `tenant_id` or `matched_tenant_id`, a tenant inserting only a top-up matched to itself, VASPRO's paybill rows for `payments_system`; statements and exceptions own-only, VASPRO's for `payments_system`, all readable by staff, who resolve exceptions; statement lines follow their import; STK callbacks `payments_system` only.
>
> **Built in task 4.3 (11 Nov 2026, OQ-22).** No schema change.
> - **Rails** mirror the country packs' new `rails` block at startup; one the packs no longer list is retired, never deleted.
> - **Credentials** of VASPRO's paybill are entered by staff through the ops CLI (`vaspro payments`), `created_by` the staff member found by email. Storing one retires the one it replaces **and returns an active account to `pending_verification`** until a test call (a fresh OAuth fetch) works again with the new set; only then is it `active` (`rail_account.verified`).
> - **Account numbers** are issued on first use: 6 random characters and 2 check characters (Σ (i+1)·vᵢ mod 1021), which catch every single-character typo and every swap of neighbours. Only an active paybill is ever offered.
>
> **Built in task 4.4 (11 Nov 2026, OQ-22).** No schema change.
> - **STK top-ups:** the intent is recorded `created` before the push and `pending` with the `CheckoutRequestID` after it. A callback is recorded in `stk_callbacks` first and applied once the intent is found, so one that beats the push's response isn't lost.
> - **A confirmed payment** becomes a `matched` notice (the rail's amount, not the intent's) and one ledger `topup`, keyed `topup:<notice id>` and referencing the notice.
> - **Exceptions about a client's top-up** (`amount_mismatch`, `status_mismatch`) carry that client's `tenant_id` and reference the intent; reconciliation's own exceptions on VASPRO's paybill (4.6) have none.
> - **A success after a reported failure or expiry** is still credited, and flagged. **A payment reported only by STK query** (no receipt, no amount) is never credited: it's flagged once and waits for a confirmation.
>
> **Built in task 4.5 (11 Nov 2026, OQ-22).** Migration `20261111100000_suspense.sql` adds **`collection_notices.suspense_transaction_id`**, the ledger posting that put an unmatched payment into suspense. `ledger_transaction_id` stays the posting that credited a client's wallet.
> - **Paybill payments:** a valid, issued account number credits that client's main wallet (Dr provider clearing, Cr main wallet, key `topup:<notice>`). Anything else (blank, mistyped, unissued) is a `suspense` notice and a system posting into suspense (Dr provider clearing, Cr `suspense`, key `suspense:<notice>`), with `topup.unmatched`.
> - **Staff matching:** staff name the client's account number; with staff role and a fresh step-up, the notice is locked and moved out of suspense once, and only after its suspense posting exists (Dr `suspense`, Cr main wallet, key `match:<notice>`), with `collection_notice.matched`. Every posting is type `topup` and references the notice.
>
> **Built in task 4.6 (11 Nov 2026, OQ-22).** No schema change.
> - **A statement import** covers one local day of one VASPRO paybill (`period_start`/`period_end`, the rail's country's day), imported once.
> - **Matching:** every completed payment in on the statement is matched by receipt to a notice (`matched_type` `collection_notice`); every notice of the day must be on it.
> - **The ledger check is by reference:** each notice must have exactly its amount debited to provider clearing; every clearing debit posted in the day must be a notice's. The ledger's `ListClearingEntries` serves it, read as `ledger_audit`.
> - **Exceptions:** each gap is an exception with no tenant (`missing_in_vaspro`, `missing_on_rail`, `amount_mismatch`, `duplicate`, `ledger_mismatch`), each with `recon.exception_opened`. Money out (withdrawals, pay-backs) is recorded and left to Phase 13.
> - **`recon.statement_missing`** (an addition) reports a day with no import by the due time the next day, once.
>
> **Built in task 4.8 (11 Nov 2026, OQ-22).** No schema change.
> - **Checkout links** for top-ups are stateless: a signed token (HMAC-SHA256 under the checkout secret) carries the link ID, tenant, amount, currency and expiry.
> - **A link's payments are its state:** they're intents of purpose `wallet_topup` with `payment_link_id` set to the link ID. Paid means one succeeded; five attempts is the cap.
> - `payment_links` (above) stays Phase 13's: clients' own pay pages for their customers.

**Where the money goes**

| Flow | Rail account | Ledger |
| --- | --- | --- |
| Wallet top-up, or Pay now on a VASPRO invoice | VASPRO's paybill | Debit provider clearing; credit main wallet, or receivable for an invoice. An unmatched payment goes to suspense |
| Client collection: STK push, C2B, payment link | The client's paybill or till | None. Recorded, sent to the client as a signed payment.received webhook, and reconciled |
| B2C, B2B or bank payout | The client's own shortcode or bank account | Only VASPRO's fee: a hold on the payments token wallet at approval, captured on success through the usual usage batch |
| Airtime, data or a bill | VASPRO's provider float | A hold on the airtime wallet; each success posts its own transaction |

**Why it is built this way**

- **Credentials are envelope-encrypted** with KMS and decrypted only inside the rail adapter at call time. The API never returns them. Rotating adds a new active row and retires the old one, and an account turns active only after a test call works. v3 keeps several clients' Daraja keys, passkeys and initiator passwords in its source code; none are migrated from there. Each client re-enters them, and the old ones are revoked with Safaricom.
- **No double payouts.** The idempotency key is unique per client, and a rail receipt is unique per account. If a submit times out, the payout moves to pending\_query and the rail is asked for the outcome before any retry.
- **Fees are tokens.** A rate card sets how many payments tokens each payout kind uses, and the client's price per token, list or negotiated in `ledger.token_prices`, turns that into money. The rail's own charges hit the client's account directly and show up in statement\_lines.charges\_minor.
- **Row-level security with VASPRO's paybill.** Notices on VASPRO's paybill have no owner until matched, so their policy also checks matched\_tenant\_id. Staff reach unmatched ones through a separate operations role.
- **Reconciliation runs daily per rail account.** For client accounts it proves that every payout and collection VASPRO relayed is real. For VASPRO's paybill it also checks provider clearing in the ledger.
- **Balances on client shortcodes** are polled within the rail's limits, so the dashboard can warn before a payout fails and section 10 of the design doc can alert on a low balance.

**Card payments (task 9.7b, OQ-45)**

Cards are taken only on the provider's hosted page or by redirect: no card number, CVV or expiry ever reaches VASPRO. A payment is applied only after VASPRO asks the provider itself (`VerifyPayment`) or receives its signed webhook, never on the redirect alone. The providers are DPO, Pesapal and Paystack behind one port, chosen by configuration, plus a fake for tests and sandbox (outcomes by the amount's last digit). A saved card is the provider's reusable token, kept sealed, with only what's needed to show it:

```sql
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
  UNIQUE (first_intent_id),                    -- task 9.7b-1: one card from one payment
  CHECK ((status = 'removed') = (removed_at IS NOT NULL)),
  CHECK (environment = 'sandbox' OR provider <> 'fake'),   -- the fake never holds a live card
  CHECK (environment = 'live' OR provider = 'fake')        -- sandbox never reaches a real provider
);
CREATE INDEX card_payment_methods_tenant ON payments.card_payment_methods (tenant_id) WHERE status = 'active';
```

Pay now on VASPRO's invoices (task 9.7-2): an intent of purpose `invoice` names its invoice and `credits` (`receivable`, or `main_wallet` for a top-up request; a CHECK ties it to the purpose), and its key starts with a hash of the link's token, which scopes the link's attempts and payments without asking billing. **Card payments as built (task 9.7b-1, OQ-51):** a card intent has `card_provider`, `provider_reference` (unique per provider), **`fee_minor`** (what the payer pays on top where VASPRO adds the provider's fee, from the pack's `cards` rates; 0 where the provider adds its own, as Paystack does), `save_card` with `requested_by` (the consenting user), or `card_payment_method_id` for auto-pay's charge of a saved card; CHECKs tie each to `method = 'card'`. **Booked as a pass-through:** the payer pays the amount plus the fee; the notice and the ledger carry only the base amount, credited from the provider's card rail (`card_dpo`, `card_pesapal`, `card_paystack`, VASPRO's merchant account on each). A payment is applied only once VASPRO has asked the provider (`VerifyPayment`): on the provider's notification (`/v1/payments/callbacks/cards/{provider}/{token}`, the path token, then the provider's signature where it signs), on the payer's return (`/pay/card/return/{intent}`), or by the sweep after 30 minutes; a different amount than asked opens `amount_mismatch`. One live provider for new payments (`PAYMENTS_CARD_PROVIDER`); a saved card is charged through the provider that saved it. Card intents are `payment_intents` with method `card`, carrying the provider's reference; the first payment is customer-initiated with explicit consent and 3-D Secure, and later auto-pay charges reuse the token (merchant-initiated). Currency is KES now; the table and intents carry a currency code, so USD needs no schema change. Billing's profile names the card by `auto_pay_card_id`.

**The providers' adapters as built (task 9.7b-2, OQ-51), each provisional until a sandbox exchange is captured:** Paystack (REST, amounts in the subunit; webhooks signed with HMAC-SHA512 of the body under the secret key; **with fees passed to the customer, `requested_amount` is what VASPRO receives**; the only provider that saves cards, as an authorization code with the customer's email, `payer_email`, which a merchant-initiated charge names again), Pesapal API 3.0 (a five-minute token; decimal amounts, written from minor units as text; orders name the registered IPN; its unsigned IPN, by GET or POST, is answered with the JSON it expects; refunds by the payment's confirmation code; saves no cards) and DPO (XML API v6; createToken with the final amount, VASPRO's fee in it; its unsigned notification is answered in XML; saves no cards). **Every provider is sent the payer's email:** the signed-in user's (from identity) for a dashboard top-up, the account's billing email (from billing's `ResolvePayLink`, never shown on the page) for Pay now. **Merchant credentials** are `rail_credentials` of the card rail's merchant account (`account_type` merchant), sealed like Daraja's: Paystack `secret_key`; Pesapal `consumer_key`, `consumer_secret` and `ipn_id` (stored by the ops CLI's `register-card-notifications`, never typed in); DPO `company_token` and `service_type`. An account goes active only after a harmless call with them (Paystack's balance, Pesapal's token, DPO's verifyToken of a token that can't exist). A provider is configured by its API's URL (`PAYSTACK_BASE_URL`, `PESAPAL_BASE_URL`, `DPO_BASE_URL`).

**Events**

| Event | When |
| --- | --- |
| payment\_intent.succeeded, payment\_intent.failed | An STK push, card or bank payment ends (expired counts as failed) |
| payment.received | Money lands in a client's paybill or till |
| topup.unmatched | A payment to VASPRO's paybill could not be matched and went to suspense |
| payout\_batch.awaiting\_approval, payout\_batch.completed | Batch lifecycle |
| payout.completed, payout.failed | The rail's final result, with its receipt or PAY- code |
| rail\_account.verified, rail\_account.balance\_low | Account checks |
| recon.exception\_opened | A mismatch between a rail statement and VASPRO's records |

**From v3**

| v3 table or column | v4 | Notes |
| --- | --- | --- |
| client\_mpesa\_paybill, client\_paybill (paybill, store\_number, type\_id, organisation\_name, org\_acc\_balance) | rail\_accounts | type\_id becomes account\_type; org\_acc\_balance becomes last\_balance\_minor |
| client\_mpesa\_paybill.access\_token, expires\_on | Redis cache | Not migrated |
| client\_mpesa\_paybill.pushUrl | Webhook endpoint (Part 4) | Notices go out as signed webhooks |
| client\_mpesa\_paybill.markup\_amount, bulk\_payment\_settings.rate | ledger.token\_prices for the payments service, per client | VASPRO's fee per transaction |
| Daraja keys, passkeys and initiators in MpesaTools.php | rail\_credentials | Re-entered by each client; the exposed ones are revoked |
| bulk\_payment\_settings (merchant\_code, auth\_type, approved\_ips, max\_alert\_amount) | rail\_accounts, client limits (Part 3), API client IP allowlist, low\_balance\_minor | One v3 table splits four ways |
| mpesa\_transactions, mpesa\_transactions\_failed | collection\_notices | Imported read-only; history depth to agree |
| mpesa\_transactions\_summary | Not migrated | Reports query notices directly |
| mpesa\_checkout, mpesa\_checkout\_api\_request | payment\_intents | CheckoutRequestID becomes rail\_request\_id |
| bulk\_payment\_request | payout\_batches | v3 records VAT on its fee as rate × 0.016, which is 1.6%, not 16%; to confirm |
| bulk\_payment\_transaction, mpesa\_withdrawal\_dlr | payouts, payout\_attempts |  |
| b2b\_transfer, b2b\_transfer\_response | payouts with kind b2b |  |
| client\_b2b\_constraint | beneficiaries, allowlisted |  |
| utilities\_transactions | payouts with kind airtime, data or bill |  |
| utility\_provider\_float | provider\_floats |  |

## 8. Uploaded files and retention

An uploaded file is a temporary input: the rows taken from it are the record, and the file itself is deleted soon after processing ends. Contact files go 2 days after processing; payout files go after 30 days (decided 16 Nov 2026).

**Rules**

- **Each service owns its uploads** in its own schema (`contacts.imports` now, campaign and payout uploads later), so the one-schema-per-service rule holds. The shared mechanics live in `platform/uploads`: signed upload and download links, the quarantine-to-final move, scanning, encryption and the sweeper.
- **Files never pass through the gateway.** The client gets a signed link and uploads straight to a quarantine area in object storage. The service then reads the file, checks it, encrypts it under its final key and deletes the quarantine copy. Downloads come back through the service: stored files are encrypted, so a link straight to storage would only hand out ciphertext. The service signs a short-lived link to its own route, then decrypts the file and streams it through the gateway (decided 16 Nov 2026, task 6.2a, OQ-25).
- **Same protection as KYB documents:** type checked from the content (not the name), ClamAV scan, SHA-256, envelope encryption. An infected file fails and is deleted at once, not after 2 days.
- **Object keys are built from the tenant and the upload's ID**, never from anything the client sends: `uploads/<class>/<tenant>/<id>`.
- **Processing streams the file** in batches and never loads it whole, with progress counts the dashboard can show.
- **The clock starts at a final status**, and files that are abandoned or never uploaded expire too, so nothing stays forever.
- **Two separate states:** how far processing has got (`status`), and whether the file still exists (`delete_after`, `deleted_at`). After deletion the row, its counts and its per-row errors stay; only the files are gone.

| Retention class | Used for | Files deleted | Data kept |
| --- | --- | --- | --- |
| `transient` | Contact imports, campaign recipient files, and the error reports made from them | 2 days after a final status | Contacts until the client deletes them; messages per decision 9 |
| `financial` | Payout batch files and their result reports; paybill statement files if kept | 30 days after a final status | Payout and statement rows in the database, for as long as finance and tax rules require |
| Records (not in this scheme) | KYB documents | Kept while the account is active; see open points | — |

```sql
-- contacts.imports carries the columns every upload table uses. Payments adds the same
-- file columns to payments.payout_batches in Phase 13, with retention_class 'financial'.
CREATE TYPE contacts.import_status AS ENUM
  ('awaiting_upload', 'scanning', 'validating', 'processing',
   'completed', 'completed_with_errors', 'failed', 'cancelled', 'expired');

CREATE TABLE contacts.imports (
  id                 uuid PRIMARY KEY,
  tenant_id          uuid NOT NULL,
  group_id           uuid,                         -- add the imported contacts to this group, if set
  status             contacts.import_status NOT NULL DEFAULT 'awaiting_upload',
  file_name          text NOT NULL,                -- shown back to the client; never used in a path
  content_type       text NOT NULL CHECK (content_type IN ('text/csv',
                       'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet')),
  size_bytes         bigint CHECK (size_bytes > 0),  -- known after upload; capped by config
  sha256             bytea,                        -- of the plaintext
  object_key         text NOT NULL UNIQUE,         -- uploads/transient/<tenant>/<id>
  error_report_key   text,                         -- rejected rows as CSV; same retention as the upload
  retention_class    text NOT NULL DEFAULT 'transient' CHECK (retention_class IN ('transient', 'financial')),
  rows_total         int,
  rows_valid         int NOT NULL DEFAULT 0,
  rows_failed        int NOT NULL DEFAULT 0,
  upload_expires_at  timestamptz NOT NULL,         -- end of the signed upload link
  finished_at        timestamptz,                  -- reached a final status
  delete_after       timestamptz NOT NULL,         -- set at creation, reset at the final status
  deleted_at         timestamptz,                  -- files removed; the row and its results stay
  created_by         uuid NOT NULL,
  created_at         timestamptz NOT NULL DEFAULT now(),
  version            bigint NOT NULL DEFAULT 0,
  CHECK ((finished_at IS NULL) = (status IN ('awaiting_upload', 'scanning', 'validating', 'processing')))
);
CREATE INDEX imports_tenant ON contacts.imports (tenant_id, created_at DESC);
CREATE INDEX imports_to_purge ON contacts.imports (delete_after) WHERE deleted_at IS NULL;

CREATE TABLE contacts.import_errors (             -- one row per problem; no file needed to show them
  import_id   uuid NOT NULL REFERENCES contacts.imports (id),
  tenant_id   uuid NOT NULL,
  row_no      int NOT NULL,
  field       text NOT NULL DEFAULT '',
  error_code  text NOT NULL,                       -- VAL-...
  message     text NOT NULL,                       -- names the problem; never repeats the row's values
  PRIMARY KEY (import_id, row_no, field, error_code)
);
```

| Status | Meaning | Can move to |
| --- | --- | --- |
| `awaiting_upload` | Import created; signed upload link issued | `scanning`, `cancelled`, `expired` (link ran out) |
| `scanning` | File arrived: size, type and virus checks, then encrypted to its final key | `validating`, `failed` |
| `validating` | Headers matched to fields; format checked | `processing`, `failed` |
| `processing` | Rows written in batches; counts update | `completed`, `completed_with_errors`, `failed` |
| `completed`, `completed_with_errors`, `failed`, `cancelled`, `expired` | Final; `finished_at` and `delete_after` set | — |

**Flow**

1. The client creates an import with the file's name, type and size, and gets a signed upload link (valid 15 minutes) to the quarantine area. `delete_after` is set to the link's end plus 2 days, in case the upload never happens.
2. The browser uploads the file straight to storage, then tells the API the upload is complete.
3. The service checks, scans and encrypts the file, deletes the quarantine copy and starts processing.
4. At a final status the service sets `finished_at`, resets `delete_after` (2 or 30 days by class) and publishes `contact_import.finished`, which clients can receive by webhook.
5. Until `delete_after`, the client can download the original and the error report through short-lived signed links. After it, the download returns a clear "file deleted" error and the dashboard shows the date.
6. A sweeper in each service deletes the files of every row past `delete_after`, then sets `deleted_at`. It is safe to repeat.
7. Backstops: storage expiry rules on the quarantine area (1 day) and, where the store supports them, on each class's prefix. Backups of upload prefixes are kept no longer than the files.

What stays as it is: KYB documents keep their own table and rules (§4). Paybill statement imports send their CSV in the request body, parse it in memory and keep no file.

**Open points**

- How long to keep KYB documents and other account records after an account closes, and rejected or replaced documents (proposed: 30 days after rejection). Needs counsel; the Data Protection Act requires keeping personal data no longer than needed. (Roadmap OD-23.)
- Size and row limits: proposed defaults of 100 MB and 1,000,000 rows per contact import, both configurable. *(17 Nov: the size cap is **20 MB**, under ClamAV's default 25 MB stream limit; no client is expected to need more. A 1,000,000-row file fits only with short rows, about 20 bytes each, such as a number and a first name, or as XLSX, which is compressed. The row limit is still to confirm with 6.2.)*
- Confirm whether SeaweedFS supports expiry rules for the backstop, or rely on the sweeper alone. *(16 Nov, task 6.2a: SeaweedFS 4.48 accepts a bucket expiry rule; whether it enforces one isn't tested yet, so the sweeper stays the deleter.)*

## 9. Webhooks and reporting (webhooks)

> Numbered §8 until 16 Nov 2026, when §8 became uploaded files and retention. Code comments and the Phase 5 migrations written before then cite this section as "data model §8".

> **Drafted for Phase 5 (12 Nov 2026, OQ-23)** from the plan agreed for that phase, ahead of the rest of Part 4. To be reviewed with Phase 5's pull request.

Webhooks turns the events every service already publishes into signed HTTP calls to the client's own endpoints, and copies every event into ClickHouse for reports. It reads only the event bus, never another service's schema. Each event is sent at least once and may arrive more than once or out of order, so clients deduplicate by the event ID and order by `occurred_at`.

**Which events reach clients.** Each schema in `docs/events/` says whether it is sent to clients (`"x-vaspro-webhook": true` or `false`), and a contract test fails if one doesn't say. An event sent to clients must carry `tenant_id`: it goes only to that client's endpoints. Events with no client, and those for staff and operations (reconciliation, the nightly rebuild, rail accounts, reversal requests and decisions, suspense), stay internal. The payload is the event's `data` as published.

```sql
CREATE SCHEMA webhooks;

CREATE TABLE webhooks.endpoints (
  id               uuid PRIMARY KEY,
  tenant_id        uuid NOT NULL,
  url              text NOT NULL,            -- https; the address is checked again at every connection
  description      text,
  status           text NOT NULL DEFAULT 'pending_verification'
                   CHECK (status IN ('pending_verification', 'active', 'disabled')),
  verified_at      timestamptz,              -- the last passed challenge; cleared when the URL changes
  failing_since    timestamptz,              -- the first failed attempt since the last success; NULL when healthy
  disabled_at      timestamptz,
  disabled_reason  text CHECK (disabled_reason IN ('failing', 'client')),
  created_by       uuid NOT NULL,
  created_at       timestamptz NOT NULL DEFAULT now(),
  updated_at       timestamptz NOT NULL DEFAULT now(),
  deleted_at       timestamptz,              -- kept so the delivery log still names it
  version          int NOT NULL DEFAULT 1,
  CHECK (status <> 'active' OR verified_at IS NOT NULL),
  CHECK ((status = 'disabled') = (disabled_at IS NOT NULL)),
  CHECK ((status = 'disabled') = (disabled_reason IS NOT NULL)),
  CHECK (url ~ '^https?://\S+$' AND char_length(url) <= 2048),  -- the app allows http only in development
  UNIQUE (id, tenant_id)                     -- children reference (id, tenant_id), so they share its tenant
);
CREATE INDEX endpoints_tenant ON webhooks.endpoints (tenant_id) WHERE deleted_at IS NULL;

CREATE TABLE webhooks.endpoint_secrets (
  id           uuid PRIMARY KEY,
  tenant_id    uuid NOT NULL,
  endpoint_id  uuid NOT NULL,
  ciphertext   bytea NOT NULL,               -- platform/crypto.Envelope: signing needs the secret back, so not a hash
  kms_key_id   text NOT NULL,
  fingerprint  bytea NOT NULL,               -- HMAC of the secret under a separate key, to recognise it without decrypting
  created_by   uuid NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now(),
  expires_at   timestamptz,                  -- NULL while current; rotation sets it 24 hours ahead
  FOREIGN KEY (endpoint_id, tenant_id) REFERENCES webhooks.endpoints (id, tenant_id)
);
CREATE UNIQUE INDEX endpoint_secrets_current ON webhooks.endpoint_secrets (endpoint_id) WHERE expires_at IS NULL;

CREATE TABLE webhooks.subscriptions (
  tenant_id    uuid NOT NULL,
  endpoint_id  uuid NOT NULL,
  event_type   text NOT NULL,                -- an event sent to clients, or '*' for all of them
  created_at   timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (endpoint_id, event_type),
  FOREIGN KEY (endpoint_id, tenant_id) REFERENCES webhooks.endpoints (id, tenant_id),
  CHECK (event_type = '*' OR event_type ~ '^[a-z][a-z_]*\.[a-z][a-z_]*$')
);

CREATE TABLE webhooks.deliveries (
  id               uuid PRIMARY KEY,
  tenant_id        uuid NOT NULL,
  endpoint_id      uuid NOT NULL,
  event_id         uuid NOT NULL,            -- the bus event's ID, sent as Vaspro-Webhook-Id
  event_type       text NOT NULL,
  occurred_at      timestamptz NOT NULL,
  body             bytea NOT NULL,           -- the exact bytes sent; every attempt and every replay sends them again
  status           text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'succeeded', 'dead')),
  dead_reason      text CHECK (dead_reason IN ('attempts_exhausted', 'endpoint_disabled', 'endpoint_deleted')),
  attempts         int NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  next_attempt_at  timestamptz,
  leased_until     timestamptz,              -- a worker's claim; an expired lease is claimed again
  replay_of        uuid,                     -- the delivery this replays, same tenant
  replayed_by      uuid,
  created_at       timestamptz NOT NULL DEFAULT now(),
  completed_at     timestamptz,
  CHECK ((status = 'pending') = (next_attempt_at IS NOT NULL)),
  CHECK ((status = 'pending') = (completed_at IS NULL)),
  CHECK ((status = 'dead') = (dead_reason IS NOT NULL)),
  CHECK ((replay_of IS NULL) = (replayed_by IS NULL)),
  CHECK (event_type ~ '^[a-z][a-z_]*\.[a-z][a-z_]*$'),
  CHECK (leased_until IS NULL OR status = 'pending'),
  CHECK (status <> 'succeeded' OR attempts >= 1),
  UNIQUE (id, tenant_id),
  FOREIGN KEY (endpoint_id, tenant_id) REFERENCES webhooks.endpoints (id, tenant_id),
  FOREIGN KEY (replay_of, tenant_id) REFERENCES webhooks.deliveries (id, tenant_id)
);
CREATE UNIQUE INDEX deliveries_once ON webhooks.deliveries (endpoint_id, event_id) WHERE replay_of IS NULL;
CREATE INDEX deliveries_due ON webhooks.deliveries (next_attempt_at) WHERE status = 'pending';
CREATE INDEX deliveries_log ON webhooks.deliveries (tenant_id, created_at DESC, id DESC);
CREATE INDEX deliveries_event ON webhooks.deliveries (tenant_id, event_id);

CREATE TABLE webhooks.delivery_attempts (
  id                  uuid PRIMARY KEY,
  tenant_id           uuid NOT NULL,
  delivery_id         uuid NOT NULL,
  attempt             int NOT NULL CHECK (attempt >= 1),
  started_at          timestamptz NOT NULL,
  duration_ms         int NOT NULL CHECK (duration_ms >= 0),
  request_headers     jsonb NOT NULL,        -- as sent, signature included; never the secret
  outcome             text NOT NULL CHECK (outcome IN ('succeeded', 'http_status', 'timeout', 'connect', 'tls', 'refused_url')),
  response_status     int,
  response_headers    jsonb,
  response_body       bytea CHECK (octet_length(response_body) <= 4096),  -- the first 4 KB
  response_truncated  boolean NOT NULL DEFAULT false,
  error               text,                  -- what went wrong when there was no response
  UNIQUE (delivery_id, attempt),
  CHECK ((outcome IN ('succeeded', 'http_status')) = (response_status IS NOT NULL)),
  CHECK (outcome <> 'succeeded' OR response_status BETWEEN 200 AND 299),
  CHECK (outcome <> 'http_status' OR response_status NOT BETWEEN 200 AND 299),
  CHECK ((outcome IN ('timeout', 'connect', 'tls', 'refused_url')) = (error IS NOT NULL)),
  CHECK (NOT response_truncated OR response_body IS NOT NULL),
  FOREIGN KEY (delivery_id, tenant_id) REFERENCES webhooks.deliveries (id, tenant_id)
);
```

Plus `outbox_events`, `idempotency_keys` and `processed_events` (webhooks consumes every service's events). The standard tenant policy goes on all five tables. A child row references its parent by `(id, tenant_id)`, because a foreign key check ignores row-level security: with a plain reference, a client that learned another client's endpoint ID could attach a secret, subscription or delivery to it. A `webhooks_system` role (NOLOGIN, granted `WITH INHERIT FALSE`, used only through `WithRoleTx`) lets the delivery worker claim due deliveries, read their endpoints and secrets, and record attempts across clients. Updates are limited to status, scheduling and lease columns. The service deletes nothing except subscriptions and idempotency keys: a deleted endpoint keeps its row and log. Only `webhooks_system`'s retention sweep deletes deliveries and their attempts, and clears attempts' answers (task 8.4, below).

**Endpoints**

- **Who:** creating an endpoint, changing its URL and rotating its secret need `credentials:manage` and a fresh step-up (system design §3 lists changing callback URLs). Reading needs `credentials:read`.
- **Secret:** `whsec_` plus the base64url of 32 random bytes, without padding (49 characters), shown once when the endpoint is created or rotated. On rotation the old secret stays valid for 24 hours and both signatures are sent. Rotating again inside those 24 hours expires the older one at once, so no more than two are ever valid.
- **Verification:** VASPRO POSTs a signed `webhook.verification` body with a random `challenge`. The endpoint must answer 2xx within 10 seconds with `{"challenge": "<the same value>"}`. Until it does, the endpoint is `pending_verification` and receives nothing. Creating an endpoint doesn't send the challenge (the client must first configure the secret it was just shown); the client asks for it, with `credentials:manage` and no step-up. A new URL sends the endpoint back to `pending_verification`. A disabled endpoint is re-enabled by passing the challenge, and an active one can be checked again (a failed check leaves it active: deliveries, not checks, disable). The endpoint is marked verified only if it wasn't changed while the challenge was out. A failure is VAL-4018. A challenge isn't a delivery, so it writes no attempt.
- **Limits:** at most 16 undeleted endpoints per client (configurable); a description of at most 255 characters; subscriptions are event types sent to clients, or `*`, replaced as a set when changed.
- **Allowed URLs:** `https` only, with no user information in the URL. Every connection (the challenge included) refuses private, loopback, link-local, multicast and cloud-metadata addresses after DNS resolution, so a name that later resolves inward is still refused. Redirects are never followed. A refused URL is VAL-4019. Plain `http` and private addresses are allowed only behind a development and test setting.

**Signature**

Every request carries:

| Header | Value |
| --- | --- |
| `Vaspro-Webhook-Id` | The event ID; the same on every attempt and every replay |
| `Vaspro-Webhook-Timestamp` | Unix seconds when this attempt was signed |
| `Vaspro-Webhook-Signature` | `v1=` and the lower-case hex HMAC-SHA256, keyed by the endpoint's whole secret string (`whsec_` included, nothing decoded), of the timestamp as sent, a full stop and the body. During a rotation, two such values separated by a space, the current secret's first |

The body is the event envelope without its trace ID: `{"id", "type", "version", "tenant_id", "occurred_at", "data"}`. Clients compare the signature in constant time, accept any listed `v1=` value (ignoring other schemes, which a later version may add), and refuse a timestamp more than 5 minutes from their clock. Snippets for Go, PHP, Node and Python, in `docs/webhooks/verify/`, are tested against VASPRO's signer through golden vectors (`make test-contract`).

**Delivery**

- **Fan-out:** for each event sent to clients, one delivery per active, undeleted endpoint of that client subscribed to its type, written in the same transaction as `processed_events`. A redelivered event makes no second delivery. Webhooks consumes the accounts, ledger and payments streams, and its own for `webhook_endpoint.disabled`. An event is sent only when its envelope's `tenant_id` is set and equals its data's; anything else is acknowledged and dropped.
- **Attempts:** only a 2xx answer is success. Each request has a 10-second timeout. Workers claim up to a batch of due deliveries with `FOR UPDATE SKIP LOCKED` and a lease (5 minutes, longer than a batch for one endpoint takes), and send them on a bounded pool (16) with a limit per endpoint (4), so one slow endpoint can't hold up others. Every replica runs them. An attempt is recorded only from the attempt count it was claimed at, and the attempt number is unique per delivery, so a lease that ran out can't make two records of one attempt. Each attempt keeps the request headers as sent (the signature, never the secret) and the first 4 KB of the answer.
- **Retries:** 11 attempts: one at once, then after waits of 30s, 2m, 10m, 30m, 1h, 3h, 6h, 12h, 24h and 24h (about 71 hours in all; OQ-23), each varied by up to ±10%. After the last one the delivery is `dead` (`attempts_exhausted`). The schedule, jitter, pool and lease are configuration.
- **Endpoints not active:** a delivery to a deleted endpoint is `dead` (`endpoint_deleted`) and to a disabled one `dead` (`endpoint_disabled`), with no attempt. A delivery to an endpoint waiting for verification again (its URL changed) is held: still pending, no attempt counted, looked at again each minute, and sent once the new URL passes the challenge.
- **Disabling:** an endpoint whose attempts have all failed for 72 hours is disabled (`failing`). Its pending deliveries become `dead`, and `webhook_endpoint.disabled` is published. Any success clears `failing_since`. Clients can also disable an endpoint themselves (`client`).
- **Replay:** a client can replay any delivery to an active endpoint. A replay is a new delivery with `replay_of` set, the same event ID and the same body, signed with a new timestamp.
- **Test events:** a client can send a `webhook.test` event to an endpoint. It goes through the ordinary delivery path and log.

**API** (`docs/api/webhooks.yaml`, task 5.5)

Under `/v1/webhooks/tenants/{tenantId}/`, through the gateway with a dashboard session: endpoints (list, create, read, change, delete), `verification` (also re-enables), `secret-rotations`, `disable` (the client's own, `client`; its pending deliveries end as `endpoint_disabled`), `test-events` (to an active endpoint; data names the endpoint), and the delivery log: `deliveries` newest first with filters by endpoint, status, event type and event ID and a cursor, one delivery with its body and every attempt and its answer (a body that isn't UTF-8 is base64), and `replays`. Reads need `credentials:read` and writes `credentials:manage`. Creating, changing a URL and rotating also need a fresh step-up. A secret is never stored in the idempotency record: a retry with the same key gets `secret: null` (OQ-24).

**ClickHouse**

Every event on the bus, sent to clients or not, is copied into one table. Inserts are batched and acknowledged only after they land, so an event can be inserted twice, and the table collapses copies by event ID. Report queries read it with `FINAL`.

```sql
CREATE TABLE events (
  id           UUID,
  type         LowCardinality(String),
  version      UInt16,
  tenant_id    UUID,                          -- the nil UUID for events with no client
  source       LowCardinality(String),        -- the publishing service
  occurred_at  DateTime64(3, 'UTC'),
  data         String,                        -- the event's data as JSON
  ingested_at  DateTime64(3, 'UTC') DEFAULT now64(3)
) ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toYYYYMM(occurred_at)
ORDER BY (tenant_id, type, occurred_at, id);
```

**The sink** (task 5.6): webhooks reads every stream (identity, accounts, ledger, payments, and its own events, not its dead letters) with a durable batch consumer per stream. Up to 1,000 events, or what arrived within a second, go in one insert, and the batch is acknowledged only after it lands; a failed insert sends the whole batch again, and after 10 tries each event goes to `webhooks.dead_letter.clickhouse`. A message that isn't an event is skipped. `source` is the subject's first part. Migrations are goose's in `migrations/clickhouse/`.

**The first reports**, each read with `FINAL`:

- **A client's daily wallet activity** (`getDailyActivity`, `billing:read`, at most 92 days), per day and currency, in the time zone of the client's country from its pack:
  - money credited (`wallet.credited`) and how many were top-ups;
  - what token purchases cost (`tokens.purchased.cost_minor`);
  - the value and count of usage (`usage.posted`).
- **Top-ups per rail per day** across clients: `wallet.credited` of type `topup` by its `rail`, `unattributed` for one with none (a staff match out of suspense, whose money came in on the paybill). For staff; no API yet.
- **Events per type per UTC day.** For staff; no API yet.

**Events**

| Event | When |
| --- | --- |
| webhook\_endpoint.disabled | An endpoint failed for 72 hours and was disabled. Sent to the client's other endpoints; monitoring's client alerts (Phase 16) turn it into email or SMS |

`webhook.verification` and `webhook.test` appear only in webhook bodies, never on the bus.

**From v3**

| v3 | v4 | Notes |
| --- | --- | --- |
| client\_mpesa\_paybill.pushUrl | `endpoints`, subscribed to `payment.received` | As section 7 says. Imported in Phase 18, and verified with the challenge before anything is sent |
| Other callback URLs (DLR, MO, USSD) | `endpoints` | To be listed from the v3 export (OQ-02) |

**Open points**

- **Fields meant for staff:** some events sent to clients carry staff user IDs and reasons (`matched_by` and `reason` on `collection_notice.matched`, `changed_by` on tier changes, `reviewed_by` on KYC decisions). They are sent as published for now. A client-facing projection per event is the alternative.
- **Retention** (task 8.4, OQ-41, enforced): an attempt's answer (`response_body`, `response_headers`) is cleared 30 days after it started, keeping its status, outcome, timing and request headers, with `trimmed_at` set (a CHECK ties them); a finished delivery and its attempts are deleted 90 days after `completed_at`, an original only once no replay refers to it. Pending deliveries are never deleted. A sweep as `webhooks_system` every `WEBHOOKS_RETENTION_INTERVAL` (1h), in batches of 1,000. ClickHouse events are kept for reports, with no limit set.
- **The inspector's change feed** (task 8.4): `deliveries.change_xid` is stamped by a trigger with the writing transaction's ID on every insert and update. `listWebhookDeliveries` answers a `changes_cursor` (the snapshot's xmin, read before the rows); polling with `changed_since` returns the deliveries stamped from there on, in stamp order, with `more` and a continuing position when a page is full. A transaction still open at a read has an ID at or above the xmin, so its rows come in a later poll: nothing is missed, and a delivery may come twice. A long-running transaction anywhere in the database holds the xmin back, so polls repeat rows until it ends.
- **A delivery's environment** is its endpoint's (8.2d); the log filters by it and shows it on every row, with each row's latest attempt. That's the developer's sandbox history; the ClickHouse business reports stay live only.
- **Sandbox and live:** an endpoint is live or sandbox, fixed when created, and receives only events of its environment (task 8.2d, §12).

## 10. Contacts and consent (contacts)

> **Drafted for Phase 6 (17 Nov 2026, OQ-26)** from the answers to the Phase 6 plan, ahead of the rest of Part 3. To be reviewed with Phase 6's pull request.

Contacts holds each client's address book (contacts with typed attributes, groups and segments), the consent every send is checked against, and the files clients import contacts from. Messaging (Phase 7) asks it two things over gRPC: may these numbers get this message, and who is in this group or segment. It reads no other service's schema; a tenant's country, which decides how numbers are read and which opt-out words apply, comes from accounts' `CheckTenantAccess`.

**Rules**

- **One contact per number per client.** A contact is keyed by its E.164 number; adding the same number again, by API or import, merges into the existing contact. Every number is normalised with the client's country pack before it's stored or checked (below). Email-only contacts, and other channel IDs (WhatsApp, Telegram), wait for those channels.
- **Consent belongs to the number, not the contact.** It is kept per client, number, channel and purpose, so it holds for sends to numbers that aren't contacts, and it survives the contact being deleted. Deleting a contact deletes the contact, its attributes and its group memberships; its consent and suppressions stay as the record of what the person chose (OQ-26).
- **The person's own choice wins.** A withdrawal made by the person (a reply keyword, the preference centre) can only be undone by the person (a start keyword, the preference centre), never by the client's API or an import. A trigger enforces it, as well as the app.
- **No phone numbers in events.** Every event is copied into ClickHouse and kept for reports (§9), so events name contacts by ID and never carry a number.
- **Personal data** (for the data catalogue): `contacts.phone_e164`, `first_name`, `last_name`, `email`, `attributes`; `consents.phone_e164` and `evidence`; `consent_events.phone_e164` and `evidence`; `suppressions.phone_e164` and `note`; `preference_links.phone_e164`; `imports.file_name`. Logs carry IDs, never a whole number.

**Numbers.** A number is read in the client's country unless it starts with `+` or `00`. Spaces, hyphens, dots and brackets are dropped. A local number is the trunk prefix and the national significant number (`0712…`), the number alone (`712…`), or the country code and number with or without `+` (`254712…`, `+254712…`). It must have the pack's length and start with one of the pack's `mobile_prefixes` (KE: `7` and `1`), since only mobiles receive messages. A number with another country code is kept if it's valid E.164 (7 to 15 digits); whether it can be sent to is messaging's call. Anything else is refused with a reason (not digits, wrong length, not a mobile), which an import reports with its row.

**Consent decisions.** For a number, channel and purpose:

| Suppressed (this channel or all) | Recorded consent | Transactional | Promotional, opt-out country (KE) | Promotional, opt-in country |
| --- | --- | --- | --- | --- |
| Yes | any | blocked: `suppressed` | blocked: `suppressed` | blocked: `suppressed` |
| No | withdrawn | blocked: `opted_out` | blocked: `opted_out` | blocked: `opted_out` |
| No | granted | allowed | allowed | allowed |
| No | none | allowed | allowed | blocked: `no_consent` |

Channels: `sms`, `whatsapp`, `email`, `telegram`, `rcs`. Purposes: `transactional` (OTPs, alerts, receipts) and `promotional` (marketing). The pack's `opt_out.promotional_requires_opt_in` picks the last two columns; KE is opt-out, with STOP enforced (a legal call, OQ-26). An invalid number is `invalid_number`, whatever else holds.

**Opt-out keywords.** A reply that is only one of the pack's `stop` words withdraws the sender's consent to promotional messages on the channel it arrived on; a `start` word gives it back. Both are recorded as the person's own choice (`actor = 'subject'`). Matching ignores case, surrounding and repeated spaces, and one trailing `.`, `,`, `!` or `?`; anything more is not a match (`stop`, ` Stop. ` and `STOP!` match, `stopped` and `please stop` don't). KE: `STOP` and `START`. Contacts exposes this as a gRPC call taking the client, channel, number and text; messaging calls it for replies from Phase 7, and decides which client a reply to a shared sender belongs to.

**Preference centre.** A link `<public base>/p/<token>` lets a person see and change their promotional consent per channel for one client, with no sign-in. The token is 12 characters from 62 (about 71 bits), stored only as its SHA-256; there is one per client and number, it lasts 90 days, and issuing it again replaces it. Messaging asks for one when it builds a promotional message; a client can issue one by API. The page and its API are public, served by contacts through the gateway with a content security policy like `/pay/` (4.8).

*As built (task 6.4):*
- **Recording consent:** the client records a grant or withdrawal per number, channel and purpose, with optional evidence (at most 500 characters). Over a person's own withdrawal, a client grant is VAL-4026 and a client withdrawal changes nothing. `consent.withdrawn` is published when a consent becomes withdrawn, not when it already was. Each change is a `consent_events` row; a lookup shows the last 50.
- **Lookup:** the number goes in a POST body (`consent-lookups`), never the URL, and needs `contacts:read`. It returns the consents, suppressions, the decision for every channel and purpose, and the history.
- **Suppressions:** added per channel or for every channel (adding one already there returns it), listed by number then channel with a cursor, and removed by number and channel in a POST body.
- **The preference page** offers SMS and WhatsApp, the channels VASPRO sends promotional messages on; email, Telegram and RCS join with those channels. It shows the number masked (`+254 7•• ••• 501`), and receiving is the decision for promotional messages, so a suppressed channel shows as off. **It doesn't name the client** (open point below). Viewing or changing stamps `last_used_at`.
- **Work done for no user** (reply keywords, the preference page, links messaging asks for) reads numbers and keywords with the one loaded pack, as imports do (open point).
- **A pack without an `opt_out` block** has no keywords and is treated as opt-in, failing closed.

**Segments.** A segment is a saved filter over a client's contacts, evaluated when it's used, so it always reflects current contacts.

```json
{"all": [
  {"field": "attributes.county", "op": "eq", "value": "Nairobi"},
  {"any": [
    {"field": "group", "op": "in", "value": ["<group id>"]},
    {"field": "attributes.joined", "op": "after", "value": "2026-01-01"}
  ]}
]}
```

- **Fields:** `first_name`, `last_name`, `email`, `created_at`, `group`, and `attributes.<key>` for any attribute the client has defined.
- **Operators** by type: text `eq`, `neq`, `in`, `contains`, `starts_with`, `exists`; number `eq`, `neq`, `gt`, `gte`, `lt`, `lte`, `between`, `exists`; date `eq`, `before`, `after`, `between`, `exists`; boolean `eq`, `exists`; group `in`, `not_in`.
- **Limits:** `all` and `any` nest at most two levels, with at most 20 conditions. A value must suit its field's type.
- **Matching:** text is compared exactly (case-sensitive), except `email`, which ignores case. `neq` and the comparisons need a value, so a contact without one doesn't match; `not_in` matches a contact in no group. `created_at` is compared as a date in the account's time zone. `between` is inclusive. Numbers are JSON numbers or decimal text, never floats.
- **Evaluation:** the filter is checked against the client's attribute definitions and groups, then turned into a SQL/JSON path with every value passed as a variable, and run by one fixed query (`jsonb_path_match` over each contact's attributes, fields and group IDs). No SQL is built from client input, and attribute keys reach the path only after matching the key pattern and a definition. **One exception, task 6.3:** `like_regex` takes no variable, so a `contains` value goes into the path as a JSON-quoted string literal read literally (flag `q`); it's tested with quotes, backslashes and regular-expression characters. A segment whose attribute or group was since deleted is refused when used (VAL-4025); a refused filter is VAL-4025 too, its detail naming the problem.
- **Performance** (task 6.3, the M4, 1,000,000 contacts in one account): counting reads every contact once, 0.6s for an attribute filter and 0.8s for a group filter (group IDs from one grouped join; a lookup per contact took 3.2s); the first page of 100 takes about 5ms (it looks groups up per contact, since it stops early). No materialised membership is needed yet.

**Imports** follow §8: a signed upload, then `scanning` (`platform/uploads`), `validating` (headers matched to fields: `phone`, `msisdn`, `mobile`, `number` or `phone_number` for the number, case-insensitive; the contact fields; then attribute keys or labels; an unknown column is reported, as a row-1 error VAL-4021, and ignored; no number column, or two columns for one field, fails the import) and `processing`.
- Rows are read as a stream and written in batches of 1,000. Each batch goes as one JSON array (`jsonb_to_recordset`) and is merged in one statement, with its errors and counts in the same transaction. A CSV's separator (comma, semicolon or tab) is taken from its header line, and a row that isn't UTF-8 is refused (VAL-4021); an XLSX is held in memory, within the 20 MB cap, and its first sheet streamed. *(Task 6.2: a JSON batch rather than the temporary table first planned, so the query stays sqlc's.)*
- Within a file a later row wins. Against an existing contact, a non-empty cell replaces the stored value, an empty one leaves it, and attributes merge key by key.
- `rows_valid`, `rows_failed` and `rows_total` (every data row read, blank ones too) advance with each batch. A worker holds a session advisory lock on the import while it works, so a worker that dies releases it, and the next one resumes after `rows_total` rows (merges are repeatable).
- A problem with the whole file is an `import_errors` row with `row_no` 0; the header is row 1, and data rows count from 2, as a spreadsheet shows them.
- **The country** whose pack reads an import's numbers is the one loaded pack's: the worker acts for no user, so it can't ask accounts' access check. A second country needs an accounts call for an account's country, or the country stored with the import (open point).
- Limits: the file at most 20 MB (§8), at most 1,000,000 rows.
- An import doesn't record consent.

```sql
CREATE SCHEMA contacts;

CREATE TABLE contacts.contacts (
  id            uuid PRIMARY KEY,
  tenant_id     uuid NOT NULL,
  phone_e164    text NOT NULL CHECK (phone_e164 ~ '^\+[1-9][0-9]{6,14}$'),
  first_name    text CHECK (char_length(first_name) <= 100),
  last_name     text CHECK (char_length(last_name) <= 100),
  email         citext CHECK (char_length(email) <= 254),
  attributes    jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(attributes) = 'object'),
  source        text NOT NULL CHECK (source IN ('api', 'dashboard', 'import', 'v3')),
  created_by    uuid,                          -- NULL for the v3 import
  created_at    timestamptz NOT NULL DEFAULT now(),
  updated_at    timestamptz NOT NULL DEFAULT now(),
  version       int NOT NULL DEFAULT 1,
  UNIQUE (tenant_id, phone_e164),
  UNIQUE (id, tenant_id)                       -- children reference (id, tenant_id), so they share its tenant
);
CREATE INDEX contacts_tenant_created ON contacts.contacts (tenant_id, created_at DESC, id DESC);
CREATE INDEX contacts_attributes ON contacts.contacts USING gin (attributes jsonb_path_ops);

CREATE TABLE contacts.attribute_definitions (   -- at most 50 per client
  tenant_id   uuid NOT NULL,
  key         text NOT NULL CHECK (key ~ '^[a-z][a-z0-9_]{0,39}$'),
  label       text NOT NULL CHECK (char_length(label) BETWEEN 1 AND 100),
  type        text NOT NULL CHECK (type IN ('text', 'number', 'date', 'boolean')),
  created_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, key)
);                                               -- a text value is at most 255 characters; numbers are decimal strings

CREATE TABLE contacts.groups (
  id          uuid PRIMARY KEY,
  tenant_id   uuid NOT NULL,
  name        text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 100),
  description text CHECK (char_length(description) <= 500),
  created_by  uuid,
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now(),
  version     int NOT NULL DEFAULT 1,
  UNIQUE (id, tenant_id)
);
CREATE UNIQUE INDEX groups_name ON contacts.groups (tenant_id, lower(name));

CREATE TABLE contacts.group_members (
  tenant_id   uuid NOT NULL,
  group_id    uuid NOT NULL,
  contact_id  uuid NOT NULL,
  added_at    timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (group_id, contact_id),
  FOREIGN KEY (group_id, tenant_id) REFERENCES contacts.groups (id, tenant_id) ON DELETE CASCADE,
  FOREIGN KEY (contact_id, tenant_id) REFERENCES contacts.contacts (id, tenant_id) ON DELETE CASCADE
);
CREATE INDEX group_members_contact ON contacts.group_members (tenant_id, contact_id);

CREATE TABLE contacts.segments (
  id          uuid PRIMARY KEY,
  tenant_id   uuid NOT NULL,
  name        text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 100),
  filter      jsonb NOT NULL CHECK (jsonb_typeof(filter) = 'object'),
  created_by  uuid,
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now(),
  version     int NOT NULL DEFAULT 1
);
CREATE UNIQUE INDEX segments_name ON contacts.segments (tenant_id, lower(name));

CREATE TYPE contacts.channel AS ENUM ('sms', 'whatsapp', 'email', 'telegram', 'rcs');
CREATE TYPE contacts.purpose AS ENUM ('transactional', 'promotional');

CREATE TABLE contacts.consents (                 -- the current state; consent_events is the history
  tenant_id    uuid NOT NULL,
  phone_e164   text NOT NULL CHECK (phone_e164 ~ '^\+[1-9][0-9]{6,14}$'),
  channel      contacts.channel NOT NULL,
  purpose      contacts.purpose NOT NULL,
  status       text NOT NULL CHECK (status IN ('granted', 'withdrawn')),
  actor        text NOT NULL CHECK (actor IN ('client', 'subject')),
  source       text NOT NULL CHECK (source IN ('api', 'dashboard', 'keyword', 'preference_centre', 'v3')),
  evidence     text CHECK (char_length(evidence) <= 500),   -- how the client obtained it, when the client records it
  recorded_by  uuid,                            -- the client's user; NULL when the person acted
  recorded_at  timestamptz NOT NULL,
  version      int NOT NULL DEFAULT 1,
  PRIMARY KEY (tenant_id, phone_e164, channel, purpose),
  CHECK ((actor = 'subject') = (source IN ('keyword', 'preference_centre'))),
  CHECK ((actor = 'client') = (recorded_by IS NOT NULL) OR source = 'v3')
);
-- A trigger refuses an update by actor 'client' of a row withdrawn by actor 'subject'.

CREATE TABLE contacts.consent_events (           -- append-only
  id           uuid PRIMARY KEY,
  tenant_id    uuid NOT NULL,
  phone_e164   text NOT NULL,
  channel      contacts.channel NOT NULL,
  purpose      contacts.purpose NOT NULL,
  status       text NOT NULL CHECK (status IN ('granted', 'withdrawn')),
  actor        text NOT NULL CHECK (actor IN ('client', 'subject')),
  source       text NOT NULL,
  evidence     text,
  recorded_by  uuid,
  occurred_at  timestamptz NOT NULL
);
CREATE INDEX consent_events_number ON contacts.consent_events (tenant_id, phone_e164, occurred_at DESC);

CREATE TABLE contacts.suppressions (             -- the client's own do-not-contact list
  tenant_id    uuid NOT NULL,
  phone_e164   text NOT NULL CHECK (phone_e164 ~ '^\+[1-9][0-9]{6,14}$'),
  channel      contacts.channel,                -- NULL: every channel
  reason       text NOT NULL CHECK (reason IN ('client_request', 'complaint', 'invalid', 'other')),
  note         text CHECK (char_length(note) <= 500),
  created_by   uuid NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now(),
  UNIQUE NULLS NOT DISTINCT (tenant_id, phone_e164, channel)
);

CREATE TABLE contacts.preference_links (
  tenant_id     uuid NOT NULL,
  phone_e164    text NOT NULL CHECK (phone_e164 ~ '^\+[1-9][0-9]{6,14}$'),
  token_hash    bytea NOT NULL UNIQUE,          -- SHA-256 of the 12-character token
  created_at    timestamptz NOT NULL,
  expires_at    timestamptz NOT NULL,
  last_used_at  timestamptz,
  PRIMARY KEY (tenant_id, phone_e164),
  CHECK (expires_at > created_at)
);

-- imports and import_errors: §8, exactly.
-- outbox_events and idempotency_keys: §1. No processed_events until contacts consumes an event.
```

- **RLS:** the standard policy on every table above. `contacts_system` (NOLOGIN, `WITH INHERIT FALSE`, through `WithRoleTx` only) reads imports across clients to claim work and sweep files, and finds a preference link by its token hash; it can't read contacts outside a client's transaction.
- **Grants:** updates are column-limited (a contact's tenant and number, a consent's key, an import's object key and file name are never rewritten). `consent_events` and `import_errors` take inserts only. Deletes only for contacts, group members, groups, segments, attribute definitions, suppressions and idempotency keys.

**API** (`docs/api/contacts.yaml`, tasks 6.2 to 6.5). Under `/v1/contacts/tenants/{tenantId}/`, through the gateway with a dashboard session:
- contacts (list with a cursor, create, read, change, delete);
- attribute definitions;
- groups and their members;
- segments, with a count and a paged member list;
- imports (create, confirm the upload, read, list, the errors, signed download links for the file and the error report);
- consent (record a grant or withdrawal; look up a number's state, with the number in the body, never the path);
- suppressions;
- preference links.

Reads need `contacts:read`, writes `contacts:manage` (new permissions in accounts' catalogue: `contacts:read` for all four built-in roles, `contacts:manage` for Admin and Developer; OQ-26). Public, with no session: file downloads by signed link, and the preference page and its API.

**gRPC** (`proto/contacts/v1`), for messaging:
- `CheckConsent`: a client, channel, purpose and up to 10,000 numbers, one answer per number in one query (target: p95 under 200 ms for 10,000 numbers on the reference machine);
- `ExpandAudience`: a group or segment's numbers with consent applied, streamed in pages, with how many were blocked and why;
- `RecordReplyKeyword`;
- `IssuePreferenceLink`.

*As built (task 6.5):* `CONTACTS_GRPC_ADDR` (`:9093`), plaintext until Phase 17's mTLS, trusting the tenant a request names.
- **`CheckConsent`** answers in the request's order. A number that isn't valid is answered `invalid_number`, not an error. More than 10,000 numbers, or an unknown channel or purpose, is INVALID_ARGUMENT. One query (`ConsentForNumbers`) reads each distinct number's consent and suppression.
- **Measured** on the reference machine: 10,000 numbers, in an account with 200,000 consents and 20,000 suppressions, have a p95 of 49ms over gRPC (target 200ms).
- **`ExpandAudience`** streams pages (1,000 contacts by default, at most 5,000), newest first. Each page is read and checked in one tenant transaction, so a long stream sees contacts as they change. Each page carries its allowed recipients and blocked counts by reason, and the last is marked. An unknown group or segment is NOT_FOUND, and a segment whose attribute or group was deleted is FAILED_PRECONDITION.
- **An account's country** for these calls is the one loaded pack's (the open point below).

**Events**

| Event | When |
| --- | --- |
| contact\_import.finished | An import reached a final status: its ID, status and counts. Sent to clients |
| consent.withdrawn | A number's consent for a channel and purpose was withdrawn: the contact's ID when the number is a contact, the channel, purpose, source and actor, never the number. Sent to clients |

**From v3** (task 6.6, designed in ADR 0013, built with the export; the v3 columns are unknown until an export exists, OQ-02 and OQ-27)

| v3 | v4 | Notes |
| --- | --- | --- |
| Contact lists (`list_ids` in `VASPRO_BULK_COMPOSE`) | `groups` | One group per list |
| Contacts in those lists | `contacts` with `source = 'v3'`, and `group_members` | Numbers normalised as above; invalid ones flagged, not imported |
| Opt-outs or blacklists, if v3 keeps them | `consents` withdrawn (`source = 'v3'`) or `suppressions` | To find in the export |

ADR 0013's choices:
- lists map to groups through a new `v3_list_map`, so a re-run finds them;
- numbers in several lists become one contact in each group;
- an opt-out becomes the client's withdrawal of promotional SMS, or a suppression, unless v3 records it as the person's STOP reply;
- extra columns come in only when an operator file maps them;
- the import publishes no events.

**Open points**

- **Promotional consent model:** opt-out with STOP enforced for KE, set per pack; to confirm with counsel against the Data Protection Act's direct-marketing rules (OQ-26).
- **What STOP covers:** promotional messages on the channel it arrives on. Whether a person can also stop transactional messages through the preference centre is open; for now only the client can, by suppressing the number.
- **A suppression list across all clients** (complaints, a regulator's do-not-disturb list): deferred (OQ-26).
- **Declared consent on imports,** for opt-in countries: not in Phase 6.
- **`import_errors` references `imports (id)`** as §8 gives it, not `(id, tenant_id)`. Only the service writes it, from its own rows, so a client can't point one at another client's import.
- **An import's country:** read from the one loaded pack until a second country exists (see Imports above). The same holds for reply keywords and the preference page (task 6.4) and the gRPC calls (task 6.5). Accounts' `CheckTenantAccess` needs a user; a user-free lookup of an account's country (and display name, for the preference page) would close all of these.
- **The preference page doesn't name the client** whose messages it controls: contacts has no account's display name, and the page acts for no user, so it can't use accounts' access check. A public name lookup in accounts, or the name stored with the link, would fix it (task 6.4; to decide).
- **Segment performance** on a million contacts: measured in 6.3 (above), under a second per count. A materialised membership stays the fallback if accounts grow well past that.

## 11. Messaging (messaging)

> **Drafted for Phase 7 (23 Nov 2026)** from the agreed Phase 7 plan, ADR 0014 and the v3 findings, ahead of the rest of Part 3. SMS only; WhatsApp, Telegram, email and RCS reuse it from Phase 15. To be reviewed with Phase 7's pull request.

Messaging accepts a client's messages, checks them, charges them in tokens, hands them to the existing SMS engine (ADR 0014) and follows them to a final status. It asks other services over gRPC and reads no other schema: accounts for the client's country, zone, tier, services and tier caps (`DescribeTenant`, user-free, so an API client's sends work too; answered 24 Nov), contacts for consent and audiences (`CheckConsent`, `ExpandAudience`), and the ledger for the rate and the holds (`RateFor`, new; `PlaceHold`, `CaptureHold`, `ReleaseHold`). It keeps no SMPP binds or failover state: the engine sends.

**Rules**

- **Nothing moves before acceptance.** A message is validated, checked for compliance and limits, rated and held, in that order (system design §5). A refusal at any step costs nothing. A single send that's refused is answered with its problem and stores nothing; in a batch or campaign each refused recipient is stored as `rejected` with its code, so the client sees which, and holds nothing.
- **One message per recipient.** Each has a UUIDv7 ID (public `msg_…`) and a correlator from `messaging.sms_correlator_seq` (ADR 0014), sent to the engine as a decimal string. A delivery report finds its message by correlator.
- **The number decides the operator** through `internal/msisdn` (v3's prefix table, `UNKNOWN` refused, VAL-4020), and the operator decides the routing fields through `internal/routing` (a placeholder or missing network is RTE-6001, new). Phase 7 sends to Kenyan numbers only.
- **Sender IDs:** in Phase 7, only the pack's VASPRO sender IDs (`sms.sender_ids`); any other is RTE-6020. Clients' own sender IDs are Phase 12's applications.
- **Charging in tokens.** Tokens for a message = segments × the rate card's `tokens_per_event` for the client, country, operator and purpose, from the ledger (`RateFor`: the client's own card before the standard, a named operator and variant before any, the latest start; none is BAL-4008). Standard cards come from the pack's `rate_cards`, synced by the ledger at startup (answered 24 Nov; KE: 1 per segment). A failure is billable when its reason is billable in the error catalogue (none is today). A single send holds its tokens (`reference_type = 'message'`); a campaign holds per hand-off batch of at most 500 (`'message_batch'`), so a 1,000,000-recipient campaign is about 2,000 holds. A hold expires one hour after the last of its messages could expire. When every message under a hold is final, the hold is captured for the delivered and billable messages (`events` = their count) and the rest released; settlement (ledger §5) does the rest. `expired` is billable only where the pack says (`sms.expired_billable`; KE: no).
- **Statuses** (system design §5): `accepted` (held) → `queued` (waiting for a send window, a throttle slot or the hand-off) → `sent` (the broker confirmed the hand-off) → `delivered` or `failed`; `expired` (DLR-7010, charged when the pack's `expired_billable` says so, KE not) when no final report arrives within the validity (`sms.validity`, KE 48 hours), counted from when the message could first go (acceptance, or a queued message's window) and stored as `expires_at`, the point its hold also counts from, so the hold always outlives it by an hour (changed in 7.10, OQ-29: §11 first said from `sent_at`); a message never handed off by then fails RTE-6002, not charged, and the worker no longer takes it; a sweep every `MESSAGING_SETTLE_INTERVAL` moves them; `rejected` before sending. A report may arrive before `sent` is recorded (the engine is fast); it's applied anyway. Final statuses never change; a later report is logged, not applied.
- **Send windows:** a promotional message outside the pack's window, judged in the zone the caller gives (the pack's window zone and a Kenyan client's zone are both Nairobi; a window can run across midnight), is `queued` until it opens, unless the request asked for refusal (`outside_window: reject`, CMP-4030). Transactional messages ignore windows.
- **Consent:** every recipient is checked with contacts' `CheckConsent` for `sms` and the message's purpose; blocked is `rejected` CMP-4030 with contacts' reason (`opted_out`, `suppressed`, `no_consent`).
- **Caps and limits:** the tier's caps (`accounts.tier_caps`, OD-04: starter 500 SMS a day, 5,000 a month, seeded by an accounts migration as metric `sms_messages`; answered 24 Nov) and the client's limits (§5.1) are counted in Redis per period in the client's time zone; the lower wins. One script checks every counter a send moves and adds to them all only if none would pass a hard limit (keys `lim:{tenant}:…` share the tenant's hash tag; tokens count in millionths; a counter lives a day past its period). A hard limit refuses (LIM-4501 messages or recipients a day, 4502 a month, 4503 a campaign, 4504 tokens a day, 4505 a month, 4506 the tier's cap), a soft one counts on and reports when it's passed. Warnings fire once per limit and period at 80% (configurable), never for tier caps. A send that fails after counting (the hold, the outbox) is taken back off.
- **Hand-off and retries:** the messages table is the queue: a worker (`messaging_system`) claims accepted messages, and queued ones whose window has opened, with `FOR UPDATE SKIP LOCKED`, publishes each through the adapter (ADR 0014), logs it in `handoffs` and marks it `sent` on the confirm, in the transaction that holds the rows. A return, a refusal or an unconfirmed publish is retried with the same correlator on the next pass, up to the pack's `sms.handoff_attempts` (KE 5, v3's blast limit), then the message is `failed` RTE-6002, not billable, and its hold released (a release the ledger misses happens at the hold's expiry). One the adapter can never send fails at once (RTE-6001 with no route, otherwise RTE-6002). **A broker that can't be reached counts against no message:** nothing is logged or counted, the messages wait, and an alert is logged once until it's back (built 7.8). A report of a rejected submission (Kannel type 16) is retried the same way (7.9); the engine isn't assumed to retry.
- **Sandbox:** a sandbox credential's messages go to a simulator, never the engine, and only to the reserved numbers in `packs/<cc>/sandbox.yaml` (`packs/sandbox.schema.json`; KE: +254700000001–099, 01–49 delivered, 50–59 absent subscriber, 60–69 unknown number, 70–79 refused by the SMSC, 80–89 delivered a minute late, 90–99 no report), which script each outcome. Live credentials can't reach the simulator either. **From 8.2b they hold, capture and release sandbox money (XTS) through the ledger as live messages do**, a campaign's batch included; a hold's auto-buy purchase is recorded in `messaging.auto_buys` (one per message or batch, referenced with its tenant) and shown on the message (`auto_buy`, with `links`) and first in its timeline. A sandbox campaign isn't checked for tokens up front: each batch's hold auto-buys, and one that can't be paid stops the campaign there (BAL-4002). §12 has the money.
  *As built (7.13, OQ-32):* messages and campaigns record their `environment`; a sandbox API client's are `sandbox` (dashboard sessions are live). Any active account may send in sandbox, whatever its tier; a number outside the block is VAL-4029 (stored rejected in a batch or campaign). A sandbox message is rated but holds and charges nothing, and counts against the account's sandbox cap for the day (`daily_cap`, KE 1,000; LIM-4501) rather than its limits or tier caps; its hold is marked settled with no ledger call. The hand-off worker and the batch hand-off claim one environment each: live to the engine, sandbox to the simulator; the engine adapter refuses a sandbox message and the simulator a live one. The simulator writes the number's scripted reports (Kannel's, with a new SMSC ID per submission) to `sandbox_reports`, and a loop delivers them through the report intake as source `sandbox`: delivered (accepted, then delivered after 2 seconds or its delay), absent subscriber and unknown number (accepted, then failed with the file's stat and err, mapped to DLR-7003 and DLR-7001 for sandbox messages), refused (handed off again on the pack's backoff, then failed once the attempts are spent), no report (expires). A report from the other environment is kept unmatched as unknown. A credential reads only its own environment's messages, campaigns and timelines; dashboard users see both, with a filter. Events carry `environment`.
- **No numbers or text in events** (they land in ClickHouse, §9): events carry the message ID, the client's reference, status, reason and counts. Clients read a message's number and text through the API.
- **Retention:** a message's number and text are kept 90 days after its final status, then the text is blanked and the number replaced by a keyed hash (`recipient_hash`, so a later lookup by number still works for disputes); statuses, codes, tokens and the hand-off and report logs (with the report's raw text redacted the same way) are kept. A legal call to confirm (Phase 7 plan, question 10).
- **Personal data** (for the data catalogue): `messages.recipient`, `messages.text`, `campaigns.text`, `delivery_reports.raw` (it carries the number); the campaign's uploaded file (§8, `transient`).

**Delivery reports** (built in 7.9; OQ-28). The engine calls `<public base>/v1/messaging/dlr/<source>/<token>` (the dlr_url ADR 0014 sends, never the client's; `source` names the report's format and its parser, `kannel_v3` for now: v3's /v3/callback/create query, GET or form POST, the correlator in `message_id`, assumed until ADR 0014's question 4 is answered). It's public through the gateway, with no Idempotency-Key, checked by the path token (hex HMAC-SHA256 of the source under `MESSAGING_DLR_TOKEN_KEY`) and by the engine's source ranges (`MESSAGING_DLR_SOURCE_CIDRS`; empty refuses all), else AUTH-4013 with nothing stored. Anything else is answered 200, its body stored as received, as `messaging_system`:
- a report that can't be read, has no correlator, carries v3's (during dual running) or names no message goes to `unmatched_reports` with its reason;
- a v4 correlator locks its message; the report is stored once per correlator, Kannel type and SHA-256 of its dlrvalue, with the `stat:` and `err:` read by key (not v3's eighth word); a repeat changes nothing;
- the type decides (`domain.DecideReport`): 1 delivered (charged); 2 failed with the pack's `dlr_reasons` reason for its operator, stat and err (the entry naming the most wins, err on a tie; none is DLR-7099), charged when the catalogue says so, and DLR-7099 when the pack's `bill_unknown_failure` is on and the SMSC had accepted it (type 8, `smsc_accepted_at`); 8 records the SMSC's acceptance; 4 only marks it sent if the confirm hasn't been recorded; 16 (the SMSC refused the submission) puts a sent message back to `accepted` with `next_handoff_at` after the pack's `resubmit_backoff`, handed off again with the same correlator within `handoff_attempts`, or fails it, never charged, once they're spent or its err is in `permanent_errors`;
- a final status is sticky: later reports are stored with effect `none`; v3's mistakes (findings §5.3) aren't repeated;
- a report that makes a message final captures its hold (the tokens, one event) or releases it, after commit; `hold_settled_at` marks it done, and a sweep every `MESSAGING_SETTLE_INTERVAL` retries any the ledger missed. Events come with 7.12.

Safaricom 6D's reports go to a separate service in v3 (ADR 0014, question 4); their format joins when it's known.

**Campaigns.** A campaign names its text, sender, purpose and audience (a contacts group, a segment, or an uploaded file through `platform/uploads`, `transient`, deleted 2 days after the campaign is expanded) and an optional schedule. At its time it's checked up front (balance for every recipient at the rate, limits; the client chooses to send up to a limit or cancel, §5.1), then expanded in pages from contacts' `ExpandAudience` (consent already applied) or the file, each page becoming messages, a hand-off batch and its hold, and handed to `VASPRO_OUTBOX_API`. Never `VASPRO_BULK_COMPOSE` (ADR 0014). Pacing is a batch rate per campaign (configurable). Memory stays flat: one page at a time.

*As built (7.11, OQ-30):*
- **Creating** (`messaging:manage`, or an API client's `sms:send`) checks the text and sender now, and takes an upload (ready, unused: one campaign per upload; VAL-4028 otherwise). A promotional campaign with `outside_window = reject` can't be scheduled outside the window (CMP-4030).
- **The up-front check**, at `scheduled_at`: contacts' `CountAudience` (consent applied) or the upload's valid rows, at the highest rate among the networks with a route, against the SMS tokens available (`GetBalances`) and the room the hard limits and tier caps leave (their counters read, not moved). Short, the campaign fails with BAL-4002 or the binding limit's code (nothing stored or held), or with `on_shortfall = send_partial` is `planned` for as many as fit. No rate is BAL-4008; a group or segment gone is VAL-4003, a segment that can't be used VAL-4025; SMS not enabled KYC-4020.
- **Expansion** runs under a session advisory lock per campaign (one runner across replicas). Each page (`MESSAGING_ENGINE_BATCH_SIZE`, 500) is checked recipient by recipient as a batch's are (the number and route, consent for a file, the rate); duplicates are dropped within the page and against the campaign (`messages_campaign_recipient`, on the hash of the E.164 number); accepted messages are counted against the limits, held as one `message_batch` hold (expiring an hour after the batch's messages could), and stored with the rejected ones, the counts and the cursor (`expand_cursor`: contacts' cursor or the file's row) in one transaction holding the campaign. A page whose hold or count fails stores nothing and gives back what it took; a hold or limit refused mid-way, or a cancellation, ends expansion there (`sending`, with the code in `reason_code`). Expansion stops at `planned`. Consent-blocked contacts count as rejected but have no row.
- **Pace** is batches a minute (`next_batch_at = now + 1 min / pace`); a runner waits for it up to `MESSAGING_CAMPAIGN_INLINE_WAIT`, else gives the campaign back until it's due. A promotional campaign outside the window pauses with `next_batch_at` at its next opening.
- **Hand-off:** a held batch goes whole to `VASPRO_OUTBOX_API` with `campaign_id` = `campaigns.engine_id` (a sequence from 9,000,000,000; ADR 0014 point 21), its messages `sent` on the confirm; a failed publish is retried whole with the same correlators up to the pack's `handoff_attempts`, then its messages fail RTE-6002 (`handoff_batches.status = 'failed'`). An SMSC refusal (type 16) of a campaign message is handed off again alone through `VASPRO_QUICK` with the campaign's `engine_id`.
- **Settlement:** a batch whose messages are all final is captured for its billable messages' tokens (their count as events) or released, then `settled`, its messages' `hold_settled_at` set; a ledger error waits for the next sweep. A campaign in `sending` has its counts brought up to date each sweep and is `completed` once no message is open.
- **Uploads** (`messaging.uploads`): a signed form (§8), confirmed, then scanned, sealed and counted by messaging_system (rows with a number v4 can send to, and the rest; blank rows skipped; at most 1,000,000), `ready` or `failed` with its code. Its file is deleted 2 days after it was refused or left unused, or, once a campaign takes it (`delete_after` NULL), 2 days after the campaign expanded it or ended.

**Tables**

```sql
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
```
Plus `outbox_events`, `processed_events` (none consumed yet; added when one is) and `idempotency_keys`.

*Changed while building (7.2): a batch's recipient that isn't a valid number is stored `rejected` with VAL-4020 and no `recipient` (its `recipient_hash` is of what was sent), since the column only takes E.164.* *Changed while building (7.1): the redaction CHECK now requires both the number and the text gone, or both kept (the draft allowed one without the other), and a trigger lets the number and text change only to NULL, since `messaging_system` needs UPDATE on them to redact.*

**RLS and roles.** The standard policy on `campaigns`, `handoff_batches`, `messages`, `handoffs`, `limits`, `limit_warnings`, `uploads` (7.11). `delivery_reports` has no client access at all: only `messaging_system` (NOLOGIN, `WITH INHERIT FALSE`, `WithRoleTx` only) reads and writes it, matches reports across clients, moves messages to final statuses, captures holds, expires and redacts. It also hands messages off (7.8): it claims due messages across clients, counts their attempts and writes the hand-off log (insert only, never read back). `messaging_service` updates columns, never a correlator, recipient hash, tenant or sender; the hand-off log is insert-only.

**HTTP API** (`docs/api/messaging.yaml`, built in 7.2: `sendMessage`, `sendMessageBatch`, `getMessage`, `listMessages`, `listLimits`, `setLimit`, `deleteLimit`; a dashboard session or an API client's token, `sms:send`/`sms:read`, forwarded by the gateway as `X-Vaspro-Client-Id`, `-Tenant-Id` and `-Environment`; the path's account must be the token's; sandbox credentials are refused (AUTH-4016) until 7.13), under `/v1/messaging/tenants/{tenantId}/`; the outline was: `messages` (POST one; GET list by status, campaign, client reference, number, with a cursor), `messages/{id}` (with its timeline: statuses, hand-offs, reports), `message-batches` (POST up to 1,000 recipients, one text or one per recipient), `campaigns` (create, schedule, cancel, read, list), `limits` (list, set with step-up, delete). Public: the delivery-report route. **New permissions** (accounts): `messaging:read` (all four built-in roles), `messaging:send` and `messaging:manage` (campaigns and limits) (Admin, Developer). *Clarified in 7.2: the draft's wording could be read as letting a Viewer send.* API clients' scopes: `sms:send`, `sms:read`.

**gRPC needed from other services:** ledger `RateFor(tenant, service, country, operator, variant)` → `tokens_per_event` (7.6); accounts' **`DescribeTenant(tenant)`** (7.4, replacing the draft's extension of `CheckTenantAccess`, which needs a user an API client's send doesn't have): country, currency, time zone, status, tier, each selected service's status (live SMS needs an active account with SMS enabled, KYC-4020 otherwise) and VASPRO's caps on the tier. Contacts' calls exist (6.5).

**Events** (sent to clients; no number or text): `message.accepted`, `message.sent`, `message.delivered`, `message.failed`, `message.expired`, `message.rejected` (tenant, `message_id`, `client_ref`, `campaign_id`, status, `reason_code`, `network`, `segments`, `tokens`, time); `campaign.completed` (counts). Webhooks consumes `MESSAGING_EVENTS` for both its fan-out and the ClickHouse sink, which holds the per-message detail usage batches refer to (§5).

*As built (7.12, OQ-31):* every status a message reaches writes its event to the outbox in the transaction that moves it, single sends and campaign messages alike, a page's or batch's up to 500 in one statement: `message.accepted` (status `accepted` or `queued`), `message.sent` (the confirm, or a report before it; once, not again after a resubmission, which sends nothing), `message.delivered`, `message.failed`, `message.expired`, `message.rejected` (a batch's or campaign's refusal; a refused single send stores nothing and sends nothing). Final events carry `billable`; all carry `sender_id`. `campaign.completed` carries the campaign's counts, `planned` and `reason_code`. **`messaging_limit.crossed`** (new): a send crossing one of the client's limits' warning level, or reaching a soft limit's value, once per limit, level and period (`limit_warnings.level`; a campaign limit's period starts with its campaign). The relay publishes on `messaging.<event>` to `MESSAGING_EVENTS`, 1,000 rows a pass (`platform/outbox` gained a limit). A message's `created_at`, its hand-offs' `at` and its reports' `received_at` are the app's clock, as its statuses are.

**Shadow mode** (7.14, OQ-33): no tables. `vaspro messaging shadow` reads a copy of v3's quick hand-offs (JSONL) and compares each with v4's decisions from the pack and the routes: route, pages, tokens, the number, sender and text checks, and the window for promotional records. It writes a summary and a differences CSV keyed by v3 outbox ID, never with a number or text (`docs/runbooks/messaging-shadow.md`).

**Timeline** (7.12): `GET …/messages/{id}/timeline`, oldest first: the statuses it reached with their reasons, each hand-off attempt (queue, attempt, outcome; a campaign message's are its batch's; never the adapter's error text), each delivery report (Kannel's type, outcome, the stat and err reported, its effect and reason; never the raw report, which carries the number, read as messaging_system after the message is found in the caller's account). Statuses come from the message's times, so a resubmitted message shows sent once, with the report that resubmitted it.

**New error codes:** RTE-6001 (422, no route configured for this network), DLR-7099 (failed, reason not given), VAL-4027 (422, message text empty or over 15 segments; added with 7.3), BAL-4008 (409, no rate card for this service; 7.6), LIM-4502 to LIM-4506 (429; 7.5); the rest exist (VAL-4020, CMP-4030, RTE-6020, DLR-7001…, LIM-4501…, BAL-4002, KYC-4020).

**From v3**

| v3 | v4 | Notes |
| --- | --- | --- |
| `outbox` (`outbox_id`) | `messages` (`correlator`) | v4's correlators start above v3's range (ADR 0014); history isn't imported in Phase 7 |
| `outbox_dlr` (2000–2003) | `delivery_reports`, `messages.status` | v3's codes map once; its DLR bugs aren't copied (findings §5.3) |
| `bulk_campaign`, `bulk_campaign_reports` | `campaigns` with counts | counters move once per message, never per repeat report |
| contact lists in `VASPRO_BULK_COMPOSE` | contacts' groups (§10) | v4 expands audiences itself |
| sender registrations (CSV, `sender_id_network`) | sender-ID data per operator | ROADMAP 18.7 |

**Open points**
- The engine owners' answers (ADR 0014, questions 1–18), especially Safaricom 6D's reports (4), `OUTBOX_API` callbacks (5) and repeats (15).
- Airtel, Telkom and Equitel's routing values (v3's `networks` table): until then they're refused.
- Retention of 90 days (a legal call).
- Contacts reads Kenyan mobiles by the pack's `mobile_prefixes` (`1`, `7`) while v3's table maps `25420` to Telkom (ADR 0014's CA-plan TODO).
- Per-client rate cards (`rate_cards.tenant_id`) are read but no API sets them yet.

## 12. Sandbox (Phase 8)

*Drafted 1 Dec 2026 for task 8.0 (OQ-34, OQ-35). Every service a sandbox credential reaches keeps its sandbox work apart from live work, and every adapter that touches the outside world has a fake for sandbox and refuses the mix both ways. Messaging's sandbox (§11, 7.13) is the pattern; this section extends it to money, payments and webhooks.*

**Rules**

- **Who is in sandbox:**
  - **an API client's environment:** a sandbox client works in sandbox, a live one live (`identity.api_clients.environment`; the gateway forwards it as `X-Vaspro-Environment`);
  - **dashboard sessions are live.**
- **Sandbox money is XTS**, ISO 4217's code for testing (2 decimals):
  - **wallets:** a client's sandbox wallets are ledger accounts in XTS, and accounts carry `environment`, `sandbox` exactly when the currency is XTS;
  - **the guards already in place:** every posting balances per currency and every line's currency must be its account's (§5, 3.2), so no posting can move XTS into KES or back. No transfer, conversion or withdrawal is possible.
  - **refused outright:** reversals and payouts (Phase 13) refuse XTS.
  - **display:** the API returns `XTS` as is; the portal shows it as "KES (test)" with a sandbox badge, never a bare "XTS" (`docs/frontend/portal-handoff.md`).
- **Prices:** a sandbox purchase uses the account's live (KES) price, the same number in XTS: a deal or list price and its tier. Sandbox charges look like live ones.
- **Free credit:** each month, the first sandbox operation tops the account's sandbox main wallet up to the pack's `monthly_credit_minor` (KE 100000, 1,000.00 XTS).
  - **The posting:** a `sandbox_credit` from VASPRO's `sandbox_issuance` account (XTS), keyed `sandbox-credit:<tenant>:<yyyy-mm>`, so a month is credited once.
  - **How much:** topped up to the amount, not by it; nothing if the wallet already holds that much.
  - **Spending it:** the client buys sandbox tokens with it through the normal purchase or auto-buy. **Every account's sandbox SMS wallet has an auto-buy rule from the start** (1,000 tokens when under 100), which the developer may change or remove; the purchase shows in the message's timeline and the send response's links. **Live accounts have no auto-buy rule unless the client sets one**, as the go-live checklist says (OQ-36).
  - **When:** on the month's first sandbox hold, purchase or balance read, in the account's time zone. Two at once make one posting (the key decides; the other carries on). A balance read never fails for the top-up and never writes against a read replica; it says when the credit next resets.
- **Charging:** sandbox messages hold and capture from the XTS SMS wallet exactly as live ones do from KES (this replaces 7.13's uncharged path; the sandbox daily cap stays).
  - **Settlement:** posts `usage` to VASPRO's revenue account in XTS with **no VAT**, since no country pack has XTS.
  - **What leaves sandbox out:** revenue, tax and finance reports, reconciliation and financial exports select `environment = 'live'`. The nightly rebuild (3.8) checks both.
- **Going live** carries nothing over: live wallets are KES accounts from the start.
- **Payments:**
  - **who:** a sandbox API client may call `createTopup`, `getTopup` and the checkout API (and so may the portal's explorer, with the user's sandbox key);
  - **the rail:** a sandbox intent's STK push goes to the **STK simulator** (rail `sandbox`, built in by migration with VASPRO's sandbox paybill, active from the start, no credentials), never Daraja; Daraja refuses a sandbox push and the simulator a live one. **As built (8.2c, OQ-37), it scripts by the whole amount's last digit** (STK amounts are whole units), from `packs/<cc>/sandbox.yaml`'s `stk_outcomes`: 0 succeeds, 1 insufficient funds (PAY-6505), 2 is never answered (pending on query until the sweep expires it, **PAY-6508**, new), 3 cancelled (PAY-6503), 4 wrong PIN (PAY-6506), 5 a timeout callback (ResultCode 1037, PAY-6504), 6–9 succeed. A sandbox push prompts only the reserved test numbers (VAL-4029). Its callbacks are Daraja's own JSON, recorded and applied in-process by the same intake as Daraja's (no source or path token: nothing outside can reach it), for the sandbox paybill only. **PAY-6508 also replaces PAY-6504 for a live intent that is never answered**, so a rail's "the payer didn't respond" and no answer at all are told apart.
  - **who:** an API client with scope `payments:topup` (top-ups and reading them) or `payments:checkout` (links), in its own account; a sandbox link and its page are in XTS, paid through the simulator. **A live client's top-up passes 8.2c-2's guardrails (OQ-38):** the payer must be on the account's **payer allowlist** (`payments.payer_allowlist`: at most 20 E.164 mobiles of the account's country, changed only in the dashboard with billing:manage and a fresh step-up, each change a `payer_allowlist.changed` event with no number; VAL-4030, VAL-4031); the amount at most the pack's `api_topups.max_amount_minor` (KE KES 150,000; PAY-6509); and at most `api_topups.per_hour` per account in a rolling hour (KE 10, counted in Redis per account; RATE-4290 with Retry-After). A replayed key isn't counted again, and one refused before its push gives its count back. A live link is held to the maximum and counted with them (its payer is whoever pays). Dashboard top-ups aren't limited by any of this; a country with no `api_topups` takes no live API top-ups (AUTH-4016).
  - **the posting:** a sandbox top-up credits the XTS main wallet from a VASPRO `provider_clearing` account on rail `sandbox` (XTS).
  - **live only:** statement imports and reconciliation; dashboard top-ups stay live.
- **Webhooks:** an endpoint is `live` or `sandbox` (at most 16 of each), and an event goes only to the client's endpoints of its environment.
  - **`environment` is required on every client event** (`docs/events/`, a contract test). Account, membership and tenant events always say `live`.
  - **an event without it** is dead-lettered and alerted, never delivered.
  - **As built (8.2d):** `webhooks.endpoints.environment` (default live; the service has no UPDATE on it); the cap of 16 is per environment; the fan-out matches the event's `data.environment`. A client event whose data has no `environment`, or another value, is logged with `alert=webhooks_event_without_environment` and sent to `webhooks.dead_letter.fanout` on its first delivery (`bus.ErrDeadLetter`), with nothing written. Internal events need none. `webhook_endpoint.disabled` carries its endpoint's environment.
  - **Who says what:** the ledger's events say `sandbox` for XTS; payments' intents say their intent's environment; accounts', contacts', C2B's, reversals', the payer allowlist's and messaging's limit events always say `live`.
- **ClickHouse:** the `events` table reads `environment` from each event (a MATERIALIZED column: `sandbox` exactly when the data says so, else `live`).
  - **live only:** business, finance and usage reports (`getDailyActivity` and the staff reports);
  - **filtered by environment:** a developer's own message history and reports in the portal.

**Adapter registries.** For each, sandbox gets the fake, and the real adapter refuses a sandbox call.

| Service | Live | Sandbox | Refusal |
| --- | --- | --- | --- |
| messaging | the SMS engine (RabbitMQ) | the simulator (7.13) | each refuses the other environment's message (`ErrWrongEnvironment`) |
| payments | Daraja | the Daraja simulator | each refuses the other environment's intent |
| accounts (KYC, registry) | the vendor | none: KYC is a dashboard flow, never a sandbox credential's | sandbox credentials never reach it |
| webhooks | the sender | the sender (the endpoint is the client's own URL) | events go only to their environment's endpoints |

**One isolation test** (8.2a) walks this table and proves a sandbox call reaches only the sandbox side, and a live call only the live side.

**Tables** (new migrations; these schemas are on `main`):

```sql
-- ledger
INSERT INTO ledger.currencies (code, minor_exponent) VALUES ('XTS', 2);
ALTER TYPE ledger.account_type ADD VALUE 'sandbox_issuance';          -- VASPRO's, XTS only
ALTER TYPE ledger.txn_type ADD VALUE 'sandbox_credit';
ALTER TABLE ledger.accounts   -- as built (8.2b): generated, so it can't disagree with the currency
  ADD COLUMN environment text NOT NULL
    GENERATED ALWAYS AS (CASE WHEN currency = 'XTS' THEN 'sandbox' ELSE 'live' END) STORED,
  ADD CHECK (type <> 'sandbox_issuance' OR currency = 'XTS'),   -- VASPRO's, by accounts_owner
  ADD CHECK (type <> 'tax_payable' OR currency <> 'XTS');       -- sandbox money carries no tax
-- A deferred trigger refuses a transaction whose lines mix XTS with another currency.
CREATE TABLE ledger.sandbox_credits (   -- the month's credit, once per account (OQ-36)
  tenant_id uuid NOT NULL, month text NOT NULL, amount_minor bigint NOT NULL,
  transaction_id uuid REFERENCES ledger.transactions (id),   -- NULL when the wallet held the level already
  created_at timestamptz NOT NULL, PRIMARY KEY (tenant_id, month));

-- payments
ALTER TABLE payments.payment_intents
  ADD COLUMN environment text NOT NULL DEFAULT 'live' CHECK (environment IN ('live', 'sandbox')),
  ADD CHECK ((environment = 'sandbox') = (currency = 'XTS'));

-- webhooks
ALTER TABLE webhooks.endpoints
  ADD COLUMN environment text NOT NULL DEFAULT 'live' CHECK (environment IN ('live', 'sandbox'));
-- ClickHouse events: environment LowCardinality(String), from the event (live where an old one has none).
```

**Packs.** `packs/<cc>/sandbox.yaml` gains `monthly_credit_minor`: the sandbox main wallet's monthly level, in XTS minor units; KE 100000.

**Open points**

- Sandbox wallets have no expiry or clean-up for accounts that never go live (system design §2's 60-day archiving covers the accounts themselves).
- A sandbox for collections and payouts (Phase 13) follows this pattern when those rails exist.

## 13. Applications (applications)

Drafted for Phase 10 (OQ-53), ahead of the rest of Part 3's USSD section. Sender IDs, shortcodes and dedicated USSD codes are applied for here, tracked through an ops ticket, approved by each operator, paid for after approval and then billed through billing's asset register (section 6). The state machine came first (task 10.3), then the flow, the tables, the pack's `applications` block and the events (task 10.0).

### State machine (task 10.3, OQ-53)

**One state per network item.** An application names its kind (`sender_id`, `shortcode`, `ussd_code`: billing's asset kinds) and one item per operator network; each item moves on its own, so a code can be active on Safaricom while still pending on Airtel (system design §7). The application shows a **summary**: the state of whichever item it waits on, in this order: what waits on the client (`client_choosing`, `approved_awaiting_payment`, `suspended`, `draft`), then staff's work (`submitted`, `sourcing_options`, `applying`), then `active`, then the endings (`rejected`, `lapsed`, `expired`, `withdrawn`); marked partly when the items differ.

**States.** The main path is `draft → submitted → sourcing_options → client_choosing → applying → approved_awaiting_payment → active`. **Sender IDs skip sourcing and choosing**: the client proposes the name, so staff apply at once. The side states are `rejected`, `lapsed`, `suspended`, `expired`, and **`withdrawn`** (OQ-53; system design §7 offers a withdraw call). Every side state but `suspended` is an ending: **reapplying is a new application**, never a move back.

| Event | From | To | Who | Kinds |
| --- | --- | --- | --- | --- |
| `submit` | draft | submitted | client | all |
| `start_sourcing` | submitted | sourcing_options | staff | shortcode, USSD |
| `offer_options` | sourcing_options | client_choosing | staff | shortcode, USSD |
| `request_more` | client_choosing | sourcing_options | client | shortcode, USSD |
| `choose_option` | client_choosing | applying | client | shortcode, USSD |
| `start_applying` | submitted | applying | staff | sender ID |
| `approve` | applying | approved_awaiting_payment | staff (the operator approved) | all |
| `reject` | submitted, sourcing_options, client_choosing, applying | rejected | staff (the operator or VASPRO refused; a reason) | all (the middle two codes only) |
| `withdraw` | any state before `active` | withdrawn | client | all |
| `pay` | approved_awaiting_payment | active | system (the invoice is paid) | all |
| `lapse` | approved_awaiting_payment | lapsed | system (the payment window passed) | all |
| `suspend` | active | suspended | staff (misuse) or system (an unpaid invoice) | all |
| `reactivate` | suspended | active | staff or system | all |
| `expire` | active, suspended | expired | staff or system (not renewed) | all |

- **Who:** the client is an account member with `applications:manage`; staff are VASPRO staff (identity's `IsStaff`); the system is the service itself (payments, timers, billing's suspension events). **Only the system activates on payment and lapses a window.** An approved code isn't rejected: it lapses or is paid.
- **Refusals,** in this order: an unknown value; a step the kind doesn't have; a step the item's state doesn't allow; someone else's step.
- **Sandbox** items run through every state unattended (system design §7): the system may take staff's and the client's steps, never touching billing or an operator. Nobody else gains a step in the sandbox.
- **Renewal** changes no state: staff record the operator's new expiry date on an active item (task 10.7).
- `internal/applications/domain` (`Decide`, `Summarise`) is the one source; the migration's state CHECK is tested equal to it.

### The flow (task 10.0, OQ-53)

- **Who may apply.** An account on **Business or above** (requirements, 29–30 Sep: Tier 1 sends on VASPRO's sender ID, so a client's own codes and names follow KYB); below it, submitting is KYC-4020. Drafting needs only `applications:manage`. **Sandbox applications need neither the tier nor the documents** (task 10.2: a developer tries the flow before KYB), and never reach staff, billing or an operator. A sandbox API client's applications are sandbox; a dashboard user chooses (live by default).
- **The wizard is the pack.** Each kind the country offers (`applications.kinds`) names its networks and the documents an application must reference. An application names one kind, at least one of the kind's networks (an item each), and for a sender ID its name (1–11 letters, digits and spaces, at least one letter; the operators' rule); for a code, an optional preference. It references the account's documents by ID (task 2.8, through a new accounts gRPC call, `ListDocuments`); **submitting** checks every required type is there and neither rejected nor expired (VAL-4000 naming what's missing, as KYB does), then opens the ops ticket and moves every item to `submitted`. Staff see the documents through accounts' staff download (task 2.9). The networks are checked against `internal/routing` at startup; one routing doesn't know stops the service.
- **The ops ticket is the workspace.** One per application, numbered from a sequence; **its reference, `APP-` and six digits, is what the client is given**. It has an assignee (any staff member), notes (staff-only unless marked for the client) and, per item, the operator's reference. Moving an item is the only way the client-facing state changes, so the two never disagree.
- **Options.** For codes, staff record each operator's options per network (the code, its setup fee and monthly or yearly fee in the account's currency, VAT inclusive or not, and how long the operator holds it), as one round; the client chooses one (`client_choosing → applying`), or asks for more, which supersedes the round. **For a sender ID**, staff record the one option (the name and its fees) when they start applying. So **every applied-for item has its chosen option, and the option carries the price.**
- **SLA timers** (the pack's `applications.sla`, in working days, Monday to Friday in the client's zone; public holidays are an open point): **sourcing** runs from submission (codes) until options are offered, and starts again when the client asks for more; **applying** runs from the choice (codes) or submission (sender IDs) until approval or rejection. A sweep on every replica sends `application.sla_crossed` at the warning (the assignee) and at the breach (escalated: an alert line `alert=applications_sla_breached`), once each; leaving the step stops the timer.
- **Payment window.** On approval, applications asks billing (a new billing gRPC call, `IssueSourceInvoice`, once per source key `application_item:<item>`) for a **one-off invoice for the option's setup fee**; it keeps the invoice's ID. The window, the pack's `payment_window_days`, **starts when billing delivers the invoice** (`invoice.issued`; an invoice still pending eTIMS can't be paid). Billing's dunning sends the reminders. **`invoice.paid` makes the item active**: in one transaction under the item's lock, the state, `activated_at`, `application.status_changed` and **`billable_asset.activated`** (asset type `application_item`, source the item, its kind, label, network, the option's recurring fee and interval, the revenue code by kind, billing starting the client's date of payment); `pay` is only allowed from `approved_awaiting_payment`, so a payment event delivered twice activates once (and billing applies an activation once per source). **A setup fee of zero issues no invoice**: the item is paid at approval. **At the window's end** (the invoice's due date, OQ-54) a sweep asks billing to clear the invoice with a full credit note (`CreditSourceInvoice`, refused once anything is paid: its payment activates instead) and lapses the item, releasing the option. Withdrawing while awaiting payment voids it too.
- **Suspension and expiry.** Billing's `asset.suspended` and `asset.reactivated` move the item (they gain `source_type` and `source_id`, additive, task 10.5); staff may suspend for misuse and reactivate (billing still bills a suspended asset, OQ-47). Staff record the operator's expiry date on an active item; renewal is due the pack's `renewal_notice_days` before it (a reminder, task 10.7); at the date, unrenewed, it expires, with **`billable_asset.released`** (released on the expiry date).
- **Sandbox:** the system takes every step after submission on a short timer, offers made-up options, and pays without an invoice; the events are real, `environment: sandbox`; no billable asset.
- **Who:** `applications:read` (all four built-in roles) reads; `applications:manage` (Admin and Developer) drafts, submits, chooses and withdraws. API clients may do the same with scopes `applications:read` and `applications:manage` (system design §7's API parity). Staff routes need staff, and a fresh step-up to reject, suspend or expire.

### The ops workflow as built (task 10.4)

- **Staff** (identity's `IsStaff`, asked on every call) work from a queue of live applications' open tickets, oldest first, optionally their own; open a ticket with its options, notes, history and timers; assign it; write notes (about one network or all, staff-only unless marked for the client); record the operator's reference per network. Moves: start sourcing; **offer a round of options** (1 to 10, each code once, fees 0 or more, monthly or yearly, in the application's currency); for a sender ID, **start applying, recording its one option (the name and its fees) as chosen**; approve; **reject with a reason and a fresh step-up**, the network's options released.
- **The client** chooses one offered option (only from `client_choosing`, only an offered option of that network; two choices at once, one wins) or asks for more (the round superseded, sourcing again). The chosen code becomes the item's label.
- **SLA deadlines,** in the country's zone: a step started on a Saturday or Sunday counts from the Monday's start; each working day moves the deadline to the same local time on the next weekday (Friday 10:00 plus one is Monday 10:00). A move within one step (submitted to sourcing; a sender ID's submission to applying) keeps its timer. A sweep on every replica finds due timers across clients, and each is warned, then escalated (`application.sla_crossed`; a breach also logs `alert=applications_sla_breached`), once, under its lock; a late sweep may do both at once.
- **The ticket closes** once every network is active or ended.
- **Sandbox:** a sweep takes each sandbox item's step once it has waited (`APPLICATIONS_SANDBOX_DELAY`): sourcing, two made-up options (shortcodes `20001`, `20002`; USSD `*384*001#`, `*384*002#`), the first chosen, a sender ID's own name, approval. No timers, never in staff's queue.

### The payment window as built (task 10.5)

- **Invoicing:** a live network approved with a setup fee is invoiced by a sweep on every replica (`RunPayments`), never inside the approval's transaction: billing's `IssueSourceInvoice` with source key `application_item:<item>`, the option's setup fee, VAT treatment and currency, the kind's revenue code (`sender_id`, `shortcode`, `ussd`) and **the pack's payment window as the invoice's payment terms**; the invoice's ID is stored on the item once. Billing answers a source's own invoice again, so a sweep that dies after billing answered just records it next time. No billing profile yet, or billing down, waits for the next sweep.
- **The window:** `invoice.issued` (billing's delivery, once eTIMS accepts) sets `payment_due_at` to the invoice's `due_at` (OQ-54).
- **Payment:** `invoice.paid` with something paid and not wholly credited moves the item to active (`pay`, by the system) and writes `billable_asset.activated` (`asset_type` `application_item`, `source_id` the item, the option's recurring fee, interval and VAT treatment, the operator, `billing_starts_on` the client's date of payment) in the same transaction, once (the inbox, then the item's state). A credit note that clears the invoice also sends `invoice.paid`; it activates nothing. A payment for an item no longer awaiting payment is logged.
- **A zero setup fee** activates at approval, with no invoice.
- **The lapse:** at `payment_due_at` the sweep asks billing to clear the invoice (`CreditSourceInvoice`, a full credit note billing raises itself); a payment on it (billing refuses) leaves the item to its `invoice.paid`. Then the item lapses (`lapse`, by the system, with a reason), its options are released, and `application.status_changed` goes to the client. Billing down waits for the next sweep.
- **Withdrawing** a network awaiting payment clears its invoice first; one with a payment can't be withdrawn (VAL-4035).
- **Billing's suspension:** `asset.suspended` and `asset.reactivated` naming `source_type` `application_item` move the item between active and suspended, by the system, once; another producer's are ignored.
- **The sandbox** pays on its own: its sweep moves an approved sandbox item to active with no invoice and no `billable_asset.activated`.
- **Consumers:** `BILLING_EVENTS` (`billing.invoice.>`, durable `applications-invoices`; `billing.asset.>`, durable `applications-assets`), waiting for the stream, 10 deliveries then `applications.dead_letter.billing`.

### Notifications as built (task 10.6, OQ-55)

- **One per change:** every move writes, in its transaction, its `state_changes` row, `application.status_changed` and one `notifications` row (unique per change). A redelivered event that moves nothing writes none of them.
- **The dashboard's list:** `listApplicationNotifications` (newest first, a `(created_at, id)` cursor, `unread`, `environment`) and `markApplicationNotificationRead`, dashboard sessions only (an API client has webhooks), `applications:read` for both. Read is per account, not per member.
- **Email:** a live move the client didn't make to `client_choosing`, `approved_awaiting_payment`, `active` (from payment, or reactivation), `rejected`, `lapsed`, `suspended` or `expired` is due an email (`email_status` `pending`, `email_next_at` the move's time); every other move is `none`. Sandbox applications are never emailed.
- **Sending:** a sweep on every replica (`RunNotifications`, `APPLICATIONS_NOTIFY_INTERVAL`) finds due emails as `applications_system`, then each in its client's transaction under its row's lock (`FOR UPDATE SKIP LOCKED`): the recipient is looked up, the email sent, and the row marked `sent` in that transaction, so it's at least once (a commit failing after a send could repeat it). **The recipient** is the application's creator (identity), else the account's billing email (accounts); with neither, `skipped`. Applications never stores it and never logs it.
- **Failures:** a lookup or send that fails is tried again 1, 5 and 15 minutes on, then hourly; 24 hours after it was first due it's `failed`, with `alert=applications_notification_failed`. The cause isn't logged (an SMTP reply may carry the address).
- **Webhooks** read `APPLICATIONS_EVENTS` (`applications.application.>`) and `BILLING_EVENTS` (`billing.invoice.>`, `billing.credit_note.>`, `billing.asset.>`) for the fan-out, and those plus `applications.billable_asset.>`, `billing.billing.>` and `billing.card_charge.>` for ClickHouse: each stream's event families, never its dead letters (`platform/bus` `FilterSubjects`).

### The console's steps, renewals and bulk updates as built (task 10.7a, OQ-56)

- **Staff suspend** a live network for misuse and **expire** one, each with a reason the client is told and a fresh step-up; **reactivate** only what staff suspended (the latest suspension's actor). Billing's suspension (`asset.suspended`, by the system) is lifted only by billing's `asset.reactivated`, which in turn never lifts staff's.
- **Expiry releases once:** expiring a live network, by staff or the sweep, writes `billable_asset.released` in the move's transaction (`released_on` today for staff, the operator's expiry date for the sweep); the move happens once, so the release does.
- **The operator's expiry date** (`operator_expires_on`) is recorded by staff on an active or suspended network, today or later; a new date is a renewal and clears `renewal_notified_at`. A network with no date never expires on its own.
- **Renewals and expiry** (`RunRenewals`, `APPLICATIONS_RENEWAL_INTERVAL`, every replica): candidates found across clients as `applications_system` with a day's margin, then each judged in its country's zone under its application's lock. The renewal falls due at the start of the day `renewal_notice_days` before the date: `renewal_notified_at` and the internal **`application.renewal_due`**, once per date; staff see it in `listApplicationRenewals`. At the start of the date, an unrenewed network expires (by the system, `Not renewed with the operator by its expiry date.`). The client is told only of the expiry (an emailed state).
- **Bulk updates:** one of staff's steps (or the operator's references) on up to 100 networks across accounts, **in one transaction**: each application locked in ID order (two bulk updates never deadlock), its account's rows under its own row-level security (`platform/db.SwitchTenant`), each network in a savepoint so every refusal is collected, and the database's deferred history check run before switching accounts (`SET CONSTRAINTS ALL IMMEDIATE`; it reads under RLS). Any refusal rolls everything back: VAL-4000 when something was asked wrongly (an unknown or sandbox application, a network it isn't for), else VAL-4035, naming every refused network.

### Checklists, operator batches and the queue's filters as built (task 10.7b, OQ-56)

- **The checklist** (`ticket_checks`): one line per document type the pack requires for the kind, the latest check counting (verified, or not with a note saying why); **staff approval needs every line verified**, one at a time, in bulk or from a results file (VAL-4035 naming what's left). The sandbox's own approval has no checklist. The ticket shows each line, `null` until checked.
- **Operator batches:** a batch (`operator_batches`, VASPRO's, no tenant or RLS) takes every live network of a kind on one operator in `applying` and in no batch (`operator_batch_items`, per account under RLS, one batch per network; up to 500, longest waiting first), across accounts in one transaction (`SwitchTenant`). Two at once share the networks out. **The filing** is a CSV, a row per network (`reference, network, kind, name_or_code, purpose, account_id, operator_reference`; a placeholder until the operators' formats are known), cells a spreadsheet would run as formulas written as text. **The operator's results** (`reference,network,result,operator_reference,reason`, approved or rejected with a reason, each network once, at most 500 rows) are applied through the bulk update's core, all or nothing: each row's reference recorded, then the network approved or rejected; a row for a network not in the batch refuses the file; a rejection needs step-up; the batch records `results_applied_at` in the same transaction.
- **The queue's filters:** an account, a kind, a network and/or state (tickets with such a network), and a reference, which finds the ticket open or closed.

### Tables (task 10.1)

```sql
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
-- plus outbox_events, processed_events (billing's events) and idempotency_keys
```

- **Guards** (as tiers' in section 4): **a new item starts in `draft`**; **an item's state changes only with its `state_changes` row in the same transaction** (from and to matching, `recorded_at = now()`), a deferred constraint trigger checked at commit. A violation is `check_violation`.
- **RLS** on every table above (standard policy). **Roles:** `applications_service` (column-limited updates; `state_changes`, `ticket_notes` and `notifications` other than `read_at` insert-only; nothing deleted but idempotency keys) and **`applications_system`** (NOLOGIN, `WITH INHERIT FALSE`): staff's queue across clients, the sweeps (SLA, payment windows, renewals, the sandbox) and billing's events.
- The state's CHECKs are the minimum; `Decide` is the rule.

### Events (task 10.0)

| Event | To clients | When |
| --- | --- | --- |
| `application.status_changed` | yes, `environment` live or sandbox | every item's state change: the item, its network, label, from and to, the event, the application's summary, a reason |
| `application.sla_crossed` | no | a staff step's warning or breach (level), with the assignee |
| `billable_asset.activated`, `billable_asset.released` | no (billing's) | an item paid; an item expired. On `APPLICATIONS_EVENTS`, subjects `applications.<event>` |

Applications consumes `invoice.issued`, `invoice.paid`, `asset.suspended` and `asset.reactivated` from `BILLING_EVENTS`.

### Codes, permissions and other services (built with their tasks)

- **New code VAL-4035** (409): application can't change this way (any refusal of `Decide`); with task 10.2. Missing documents and a network the pack doesn't offer are VAL-4000; below Business, KYC-4020.
- **Accounts:** `applications:read` and `applications:manage` (an accounts migration, task 10.2); gRPC `ListDocuments(tenant, ids)`: type and status, never content.
- **Billing:** gRPC `IssueSourceInvoice` (a one-off invoice for another service, once per tenant and source key, with its own payment terms) and `CreditSourceInvoice` (a lapse's full credit note, refused once paid; OQ-54); the `asset.*` events gain `source_type` and `source_id` (task 10.5).
- **Webhooks** fan out and sink `APPLICATIONS_EVENTS` and `BILLING_EVENTS` (task 10.6; their event families only, never their dead letters).
- **Messaging** accepts a client's active sender ID in Phase 12 (OQ-53).

### From v3 (task 10.8)

v3's sender IDs with their per-network settings, shortcodes and USSD codes: **designed in ADR 0018** (task 10.8, OQ-57), built with v3's status values and an export (OQ-53).

| v3 | v4 | Notes |
|---|---|---|
| `sender_id`, shortcode and USSD code rows | `applications` (live, `v3_source` unique, purpose "Imported from v3") | One application per v3 record, in its client's tenant (ADR 0009's map) |
| `sender_id_network` and each code's network | `application_items` | v3's numeric status → a state by the operator's `v3_statuses.csv` (`submitted`, `applying`, `active`, `suspended`, `rejected`, `expired`, `withdrawn`, or skipped); unmapped: reported, not imported |
| the code itself | `mno_options` (one, chosen) | From `applying` on; no setup fee; the recurring fee from `v3_fees.csv` |
| `reference`, `expires_on` | `mno_reference`, `operator_expires_on` | |
| (none) | `state_changes` | One row, `draft` → the state, event `imported`; a suspension recorded as staff's |
| (none) | `ops_tickets` | Open for in-flight items (SLA from cut-over), else opened and closed at import |
| v3's staff rental debits | `billable_asset.activated` | Per live or suspended item, billing from the wave's cut-over |

The import is silent: no notification, email or `application.status_changed`.

### Open points

- Public holidays in the SLA's working days (a per-country list in the pack).
- KE's values (payment window, SLAs, renewal notice, networks and documents per kind): pending ops' and finance's confirmation.
- Whether an operator's code may be held for the client while choosing (`held_until` is recorded, not enforced).

## 14. USSD (ussd)

Drafted for Phase 11 (OQ-59), as §13 was for Phase 10. Clients run USSD services on VASPRO's shared code (a **channel** or an **extension range**) or on a **dedicated code** they applied for (§13), with a **no-code menu**, their **own app** (as in v3) or a **developer callback**. Sessions are charged per session from the USSD token wallet.

### How a session reaches v4 (OQ-59, OQ-60)

- **The VASPRO USSD gateway stays.** It's a separate system v3 already uses (like the SMS engine: unchanged, its code not ours). It receives each operator's USSD traffic and calls the code's **callback URL** once per step. A code moves to v4 when the gateway's owners point its callback at v4's gateway route (`POST /v1/ussd/gateway/{gateway}`, or `.../{gateway}/{token}` with the secret in the path; `docs/api/ussd.yaml`), a cut-over step.
- **The route** (task 11.5) sits beside the clients' chain in VASPRO's gateway service: no session and no Idempotency-Key (ussd authenticates the gateway; a repeated step gets its stored answer), the caller's address as the gateway service saw it, the request validated against ussd's spec, and its own limit per address (`GATEWAY_USSD_RATE_LIMIT`, 60,000 a minute by default), since one gateway address carries every session; the clients' 1,200 a minute would refuse real traffic. A refused gateway is AUTH-4013, an unreadable request VAL-4000, an unknown gateway VAL-4003, v4's own failure SYS-9000.
- **One adapter per gateway, not per operator.** `ussd/adapters` parses the gateway's request (session ID, number, network, the code dialled, the user's input, whether the network ended the session) into the engine's terms, and writes the engine's answer back (continue with a screen, or end with one). Its format is **provisional** until OQ-60's captures exist; it's tested on fixtures. Per-operator adapters slot in behind the same interface if v4 ever replaces the gateway.
- **Authenticating the gateway** (task 11.2): per gateway, a shared secret, an IP allow-list (CIDRs), or both, and every one configured must pass; the service refuses to start for a gateway with neither, so the route is never open. The secret (32 bytes or more) comes in the `X-Vaspro-Gateway-Token` header or in the path (`POST /v1/ussd/gateway/{gateway}/{token}`), since gateways shaped like Africa's Talking's are set up with a URL only. Each secret given must match; it's compared in constant time; two are active at once, so a secret rotates without downtime. The IP is the one VASPRO's gateway service saw (`X-Vaspro-Client-Ip`, which it strips from callers), never the connection's.
- **The provisional format** (task 11.2, until OQ-60's captures; `test/contract/v3/ussd`, status `assumed`): Africa's Talking's USSD shape, which v3's other code already uses. A step is a form (`sessionId`, `serviceCode` as dialled, `phoneNumber`, `networkCode`, `text`: every input so far joined by `*`); the step's input is what `text` adds to the last step's, and the same `text` again is the gateway's retry. An end notice is the same fields with a `status`: `Success` (the app's END had ended it), `Incomplete` (read as the user's cancel; a timeout can't be told apart) or `Failed` (the network's end); any other status is refused. The answer is `CON <screen>` or `END <screen>` as plain text; an end notice gets an empty 200. A request that can't be read is refused; **a network not in the pack isn't**: the session is answered `END` with the code's unavailable message (else the pack's), logged and alerted (task 11.5).

### The session engine (task 11.3)

Pure (`ussd/domain`); the service runs it with Redis and the network.

**States:** `started` (the gateway's first request), `awaiting_app` (the menu or the client's URL is answering), `awaiting_failover` (the failover URL is answering, after the client's URL missed its share), `awaiting_user` (a screen was sent, the user is typing), `ended`. **The user's cancel, the network's end and the timeout end a session from any live state;** an empty wallet or an unavailable code ends it before the app is asked; **a code suspended or released while a session waits for the user ends it at its next step** (task 11.6), with the code's unavailable message. **Steps** count the screens sent. The table of every state × event is `TestStep_EveryStateAndEvent` (task 11.3). **A session ends once,** with one reason:

| Reason | When | What the user sees |
|---|---|---|
| `app_end` | the menu reaches an end node, or the client's URL answers END | the app's last screen |
| `user_cancel` | the gateway says the user cancelled | nothing |
| `network_end` | the gateway says the network ended or dropped it | nothing |
| `timeout` | no step within the network's session timeout | nothing (the network has already gone) |
| `app_failed` | the client's URL and its failover both missed the budget or failed | the app's **default message** |
| `no_funds` | the session's hold couldn't be placed | the app's **"service unavailable" message** |
| `charging_not_enabled` | live, before per-session charging is wired (task 11.5 until 11.7): no live session runs uncharged | the app's "service unavailable" message; **no low-balance alert to the client**, counted apart in metrics |
| `unavailable` | the code is suspended, released, or has no published app | the code's unavailable message, else the pack's |

- **The response budget** (per network, from the pack) is how long the gateway waits for v4's answer. v4 spends **the budget less a margin** (the pack's `budget_margin`) on the app: with a **failover URL**, the client's URL has the first half and the failover the second; without one, the client's URL has it all. A miss by both (or by the client's URL with no failover) answers with the default message and ends (`app_failed`). The next step tries the client's URL first again. The no-code menu answers within the budget by itself; its API-call node gets the same treatment.
- **Each step is answered once.** A repeated gateway request for a step already answered gets the same answer (the gateway retries); a step after `ended` gets the ended answer.
- **Pinned version:** a session runs the menu version published when it started, to its end; publishing or rolling back changes only new sessions.

**Live sessions** are in Redis, keyed by the gateway and its session ID, with a TTL of the network's session timeout plus a grace (refreshed per step), and **indexed by when each is due** (task 11.5): a live session at its timeout, an ended one at once. A **sweep** (every 5s) ends the sessions past their timeout (`timeout`; the user walked away and the gateway sent no notice) and records the ended ones not yet recorded; the grace (10 minutes) keeps each in Redis until it has. **A session is recorded once:** its `ussd_session.ended` event's ID is the session's, so a repeat writes nothing; a record that fails is retried by the next sweep, and the step is still answered. A session holds: the tenant, code, app and pinned version, the current node, the inputs collected so far, the hold's reference, the network and the started time. Nothing about a session is in PostgreSQL. **Personal data:** the number lives only in Redis, for the session; events carry its keyed hash (USSD's own key, as messaging hashes its recipients).

**Session events** (`ussd_session.ended`, internal) carry the code, app, version, network, reason, step count, the nodes visited and the duration; ClickHouse stores them for the analytics (sessions, completion rate, drop-off per node, timeouts, by network), as webhooks' reports read events today. **Per-day counts per tenant** are also kept in PostgreSQL (`daily_sessions`), for the low-balance warning.

### Codes (task 11.6)

- **Kinds** (billing's asset kinds): `ussd_shared_channel` (one extension on VASPRO's shared code, `*309*12#`), `ussd_extension_range` (a block of consecutive extensions on it, one asset), `ussd_code` (a dedicated code, from §13).
- **A range is an aligned block** (task 11.6, your answer): `range_size` (10) consecutive extensions starting on a multiple of it, `*309*20#` to `*309*29#`, as dialled `*309*20#-*309*29#`. Alignment binds new allocations only: v3's channels are imported (11.9) as one-wide allocations wherever they are, even inside a block, `reserved` for their owners. **A block is offered only if every extension in it is free and none is reserved.** The pool on each parent is the pack's `extensions` (KE 10 to 999).
- **Shared channels and ranges are self-service** (OQ-59): the client lists the free ones (`listFreeUssdCodes`) and claims one (`claimUssdCode`), the account's at once. Live, it's billed monthly from the day (`billable_asset.activated`: asset type `ussd_code`, source its ID, the pack's fee, `prices_include_tax` from the pack, interval `month`, no operator, revenue `ussd`). The live parent codes are **empty in KE until confirmed** and live self-service stays closed until v3's allocations are reserved (11.9); **a fee not set in the pack refuses live allocation**; the sandbox's are free, at most `sandbox_codes_per_tenant` (5) per account. **One winner per extension:** claims on a parent take turns (an advisory lock), and the exclusion constraint decides.
- **Release** (`releaseUssdCode`, shared only): live, `billable_asset.released`; running sessions end at their next step. **It then cools off** for the pack's `cooloff_days` (30): kept from everyone but its previous owner, who may reclaim it (live, once billing says nothing is owed on it: `GetAssetStanding`, failing closed); dialling it shows the pack's `released_message`. A second release answers as it is.
- **Dedicated codes** stay a staff-managed request through Applications: when `application.status_changed` says a `ussd_code` network went `active`, USSD registers the code on that network (`source` `application_item`, the item's ID). **Its label is read as dialled** (digits in levels joined by `*`, optionally led by `*` and ended by `#`: `483*55` is `*483*55#`); **a label that can't be read, or a code already registered on that network, is dead-lettered** at error level (`ussd.dead_letter.applications`), never guessed nor overwritten. Applications refuses a USSD option not in the dialled form when staff enter it, so the dead letter is a backstop. `suspended` suspends it, an ending (`expired`, `lapsed`, `withdrawn`, `rejected`) releases it; Applications bills it.
- **Billing's events** (`asset.suspended`, `asset.reactivated`, `asset.released`), by `source_type` and `source_id` (ussd's own `ussd_code`, or Applications' `application_item`), move the code once per event; a release by billing isn't told back. **A suspended or released code's running sessions end at their next step** with the code's unavailable message (the engine's `unavailable` from `awaiting_user`), and new ones are refused at their start.
- **The blocked codes** are a Redis set the consumers and releases keep, read once per step. It's **rebuilt from the database at startup and every `USSD_BLOCKED_RECONCILE_INTERVAL` (2 minutes)**: suspended codes, and released ones for the longest session timeout plus the grace. **Without Redis, running sessions go on** (fail open), logged and counted (`ussd.blocked_set.unavailable`, for the alert); new sessions are still checked against the database at their start.
- **Attaching an app** (`setUssdCodeApp`): one of the account's, of the code's environment, or none; the schema holds it too (`codes (app_id, tenant_id, environment)` references `apps`).

### Apps and menus (tasks 11.4, 11.5)

- **An app** is attached to one or more of the tenant's codes and has a **mode**:
  - **`menu`:** the no-code builder's published version;
  - **`external`:** every step forwarded to the client's URL **in the gateway's own format** and its answer relayed, so v3 clients' apps work unchanged (parity, OQ-59);
  - **`callback`:** v4's documented developer callback (task 11.5): a form with `sessionId` (v4's session ID), `phoneNumber` (`+` and the digits), `networkCode` (the pack's network, `SAFARICOM`), `serviceCode` (as dialled) and `text` (every input so far, joined by `*`); signed with VASPRO's v1 scheme (`platform/signing`, as webhooks: `Vaspro-Ussd-Timestamp`, `Vaspro-Ussd-Signature: v1=<HMAC-SHA256 of "<ts>.<body>">`) under the app's secret, KMS-sealed at rest.
  - **External** passes the gateway's request through **unchanged and unsigned** (v3's clients' apps already read it).
  - **The answer**, either way: a 2xx whose body is `CON <screen>` or `END [<screen>]`, at most 4 KB. Anything else (no answer within its share of the budget, a refused address, a non-2xx, no marker, too long) is the URL failing: the failover, then the default message.
  
  Each has a **failover URL** (optional), a **default message** (required) and an **unavailable message** (optional; else the pack's). URLs pass the SSRF guard (`platform/egress`, moved from webhooks in 11.5: https only; no loopback, private, link-local (169.254.169.254 included), CGNAT, unique-local or reserved address, nor one of those IPv4-mapped or behind NAT64's well-known prefix; checked again on the address dialled, after DNS; no proxy, no redirect).
- **Menu versions** (task 11.4): one `draft` per app is saved and saved again (`PUT .../draft`, the nodes given or a copy of the current version); **publishing** freezes it (insert-only from then: a published version is never changed) and makes it current; **rollback** makes the published version before the current one current again, and again walks further back (none earlier: VAL-4037). **A session runs the version current when it started, to its end** (pinned by ID; published versions are cached in the service, since they never change). A menu app with nothing published is `unavailable`.
- **The graph** (`menu_versions.nodes`, task 11.4): `{"start": <id>, "nodes": {<id>: <node>}}`, IDs `^[a-z][a-z0-9_]{0,31}$`, at most 200 nodes, read strictly (no unknown field). **Nodes** (OQ-59, task 11.4):
  - `menu`: `text` and 1 to 9 `options` (`label`, `next`); its screen is the text and the options numbered (`1. Balance`); a choice not offered shows it again.
  - `input`: a prompt (`text`), `validation` (`type` `text`, `digits` or `number`; `max_len` 1 to 160, `min_len`; an RE2 `pattern` the whole input matches, at most 200 characters; `min`/`max` for a number, int64), an `error` screen shown (staying on the node) when the input fails, and `next`.
  - `api_call`: `url`, `branches` (1 to 20 keys `^[a-z0-9_]{1,32}$`, each to a node), `on_error` (optional). v4 POSTs JSON, **signed** as callbacks are (v1, the app's secret, `Vaspro-Ussd-*` headers): `session_id`, `phone_number` (E.164), `network`, `service_code`, `started_at`, `sent_at`, `node`, `inputs` (what was entered at each node), `input` (the user's reply to this node's own screen, else null). The answer (2xx, at most 4 KB, strict JSON) is `{"branch": <key>}`, one the node declares, or `{"screen": "...", "end": true|false}`: `false` shows the screen and **keeps the session on the node**, the reply going in the next call's `input`. Anything else (an undeclared branch, no answer within the budget less the margin, a refused address, a non-2xx) is logged and goes to `on_error`, else the default message (`app_failed`). Its screen passes through and is counted if long, as a client URL's is.
  - `forward`: `url` and an optional `failover_url` (a menu app has neither of its own). From the forward on, each step is **the gateway's own request, unchanged and unsigned, but for `text`**: the forwarded app sees the session as if it started at the forward (`text` empty at its first call, then only the inputs entered since, joined by `*`; the same `sessionId`), since apps shaped like Africa's Talking's navigate by counting `*` levels. Its `CON`/`END` is relayed; the node's failover, then the app's default message, apply as for an external app.
  - `end`: a last screen, optional.
  - **`checkout`, `survey_question` and `reward`** (`next`, `config` an object, optional `text`) **are saved but refused at publish** (VAL-4037) until Phases 13, 14 and rewards wire them in.
- **Save checks** (VAL-4000, each problem naming its node and field): the shape and each kind's fields (a field another kind uses is refused), every reference a node, the start a node, URLs `platform/egress` allows, and **every screen within the pack's length by encoding** (a menu's as rendered, an input's prompt and error, an end's). **Publish checks** those again, and also that **every node is reachable** from the start, no kind isn't available yet (VAL-4037), and **an `api_call`'s branches and `on_error` lead to a `menu`, `input` or `end` node**, so a step makes at most one call within its budget.
- **Environments** (task 11.4, the isolation contract): **a session calls only URLs of an app of its own environment.** A code pointed at an app of the other environment is `unavailable`, logged at error; every call site (external, callback, api_call, forward) checks the session's environment against its app's before calling. The apps API never calls a URL (it only stores and checks them), so the client URLs' adapter is an event-driven exception in the isolation contract, with its proof (`TestClientURLs_NoClientOperationReachesThem`, `TestClientURLs_EnvironmentScoped`). **Sandbox sessions (11.8's simulator) are rate-limited per tenant** by the pack, so the sandbox can't be used to flood arbitrary URLs; the SSRF guard applies in both environments.
- **Secrets:** a `menu` app (its api_calls) and a `callback` app have a signing secret (32 random bytes, KMS-sealed, shown once as base64url at creation and at `POST .../secret`, which replaces it at once); an `external` app has none. A repeated Idempotency-Key replays the answer with the secret null.
- **Screens** fit the pack's length by encoding: `screen_chars` GSM-7 septets (182; an extension character counts two), or `screen_chars_ucs2` UTF-16 units (80) for a screen that isn't GSM-7 (`platform/gsm7`, moved from messaging). The builder refuses a longer screen at save and publish (11.4). **A client's URL's longer screen passes through** (v3's behaviour; the gateway or network truncates) and is counted (`ussd.screens.long`, by encoding).

### Charging (task 11.7, OQ-59; your answers of 15 Dec)

- **Hold at the start:** before the first answer, a ledger token hold on the USSD wallet (`service_wallet`, `ussd`, the pack's currency) for the network's per-session rate (`RateFor`, service `ussd`, the operator), reference `ussd_session:<session>`, **expiring an hour after the start**; an enabled auto-buy rule buys first, inside the hold. The rate and the hold share a deadline (`USSD_HOLD_SHARE`, 1s, less than every network's budget).
- **No hold, no session:** an empty wallet (or no rate for the network) ends it `no_funds` with the app's unavailable message; the ledger writes `wallet.empty` (at most hourly), which billing emails and webhooks delivers. **The ledger unreachable or past its share** ends it **`charging_failed`** with the unavailable message, and never tells the client their wallet is empty; each is logged `alert=ussd_charging_failed severity=page` and counted (`ussd.charging.failed`). A deferred charge for that case is an open question (OQ-61). A build with no ledger refuses every live session `charging_not_enabled`.
- **Capture at the end,** however it ends (the operator charges per session), once, before the session is recorded: `CaptureHold` for the rate; a repeat is the ledger's replay. A capture that fails leaves the session indexed and kept (an hour plus the grace), so the sweep retries it. The outcome is in `ussd_session.ended` (`charge`: `captured`, `captured_late`, `uncollected`, `none`) with `tokens_charged`; `daily_sessions.tokens` takes the rate. A capture after the hold expired is the ledger's late capture or uncollected charge (§5). A session that ended before its hold (`unavailable`) holds and charges nothing.
- **Never negative:** the ledger refuses a hold beyond the wallet's tokens. A negative allowance waits for the post-paid design (OQ-46).
- **The sandbox** never holds or charges (11.8's simulator starts its sessions); sandbox sessions are capped per tenant per day (the pack).
- **Low balance:** hourly, each tenant with live sessions in the **7 complete days before today** (the country's zone), or whose last level was above 0, has its USSD wallet's level set once a day (`low_balance_levels`): **N days** (the pack's `low_balance_days`) of that window's average tokens a day, to 6 places, rounded up; 0 when its use has stopped. The ledger keeps the alert and sends `wallet.low_balance` (§5). A client's own level is kept (none can be set yet).
- **Status:** `GET /v1/ussd/tenants/{t}/status` (`ussd:read`): the USSD wallet's alert, tokens available and level, the 7-day daily average, the days, and whether a USSD auto-buy rule is on, so the setup offers one (set through the ledger's auto-buy rules). The ledger's `listBalances` shows every wallet's alert too, for the dashboard's banner and API clients.

### The handset simulator (task 11.8; your answers of 15 Dec)

- **What it runs:** the same step engine as the gateway, through the apps API (`startUssdSimulation`, `sendUssdSimulationInput`, `cancelUssdSimulation`; session IDs `usim_`), so a menu can be walked with the API alone; the dashboard's handset is a thin client of it. Its gateway (`simulator`) speaks the VASPRO gateway's format, so an app run for real gets exactly what the gateway would send; its sessions are keyed apart in Redis and swept with the rest.
- **Sandbox sessions, never charged.** A **sandbox app runs for real**, dialled on its sandbox code (the pack's sandbox parent) or opened by its app (then `code` and `code_id` are null in its event). A **live menu app is previewed** (a dashboard user's only; a live external or callback app isn't run): no URL is ever called (`notPreview` guards every call site besides); an `api_call` node shows its branches and then `on_error` (`[preview] calls <url>`, `1. <branch>` …) and the input picks one, followed as the URL's answer would be; a `forward` node ends on `[preview] forwards to <url>`. A checkout, survey question or reward node in a **draft** ends on `[preview] <kind> isn't available yet`, sandbox or live.
- **A preview leaves no trace:** no `ussd_session.ended`, no daily count, nothing for ClickHouse or webhooks. A sandbox run records its event (`environment: sandbox`, `simulator: true`, `charge: none`) and its sandbox row of `daily_sessions`.
- **Version:** a menu app's published version (the default) or its current draft, copied into the session at its start; every answer says which (`"draft"` or `"published vN"`).
- **Callers:** a dashboard user with `ussd:manage`, or a sandbox API client with it (its own environment's apps only: a live app isn't found); a live API client is AUTH-4016. The number is a reserved test number (VAL-4029; `+254700000001` by default); the network one of the country's USSD networks (the first by name by default).
- **Limits per account** (Redis, failing closed): `sandbox_sessions_per_day` (KE 200, previews included; **LIM-4507**, the day the country's) and `sandbox_steps_per_minute` (KE 60, every start and input; **RATE-4290** with Retry-After). The SSRF guard applies as live.
- **Isolation:** the simulator is the one client operation that reaches the client URLs' adapter, and only for sandbox sessions; the contract's exception for `clienturl.go` names `TestClientURLs_EnvironmentScoped_Simulator` with its other proofs.
- **Later (ROADMAP 11.10):** promoting a sandbox app to live.

### The pack's `ussd` block (task 11.0)

```yaml
ussd:
  gateways:                          # the adapters this country uses (OQ-60)
    vaspro:
      networks:                      # the pack's network: the code the gateway sends (provisional MCC-MNC)
        SAFARICOM: "63902"
        AIRTEL_KE: "63903"
        TELKOM_KE: "63907"
        EQUITEL: null                # a placeholder, to confirm from the captures; maps nothing
  screen_chars: 182
  screen_chars_ucs2: 80              # a screen that isn't GSM-7, in UTF-16 units
  budget_margin: "500ms"
  networks:                          # per network: the gateway's wait, the session's life
    SAFARICOM:  {response_budget: "5s", session_timeout: "180s"}
    AIRTEL_KE:  {response_budget: "5s", session_timeout: "180s"}
    TELKOM_KE:  {response_budget: "5s", session_timeout: "180s"}
  shared_codes:
    live: []                         # VASPRO's parent codes; empty until confirmed (OD-14); 309 a candidate
    sandbox: ["999"]                 # the simulator's
    self_service_open: false         # true once v3's allocations are reserved (11.9)
    range_size: 10                   # aligned blocks (task 11.6)
    extensions: {from: 10, to: 999}  # the pool on each parent code
    cooloff_days: 30                 # a released channel kept for its previous owner
    sandbox_codes_per_tenant: 5
  fees:                              # monthly, minor units; null until finance sets them
    shared_channel_minor: null
    extension_range_minor: null
    prices_include_tax: false        # pending finance, with the fees
  unavailable_message: "This service is not available right now. Please try again later."
  released_message: "This service is no longer available."   # a released channel dialled during its cool-off
  low_balance_days: 3
  sandbox_sessions_per_day: 200     # the simulator's, previews included (task 11.8; LIM-4507)
  sandbox_steps_per_minute: 60      # the simulator's starts and inputs (RATE-4290)
```

The per-session price is a `rate_cards` entry per network (`service: ussd`, `operator`, tokens per session). **KE's values are placeholders, pending ops and finance** (budgets, timeouts, the rate, fees, the parent codes).

### Events (task 11.0)

| Event | Client-facing | Data |
|---|---|---|
| `ussd_session.ended` | no | the session (hashed number), tenant, code, app, version, network, reason, steps, nodes visited, started and ended times, tokens charged |
| `ussd_code.status_changed` | yes | the code, kind, tenant, from and to (`active`, `suspended`, `released`), reason |
| `billable_asset.activated`, `billable_asset.released` | no (billing's) | a channel or range allocated or released; on `USSD_EVENTS`, subjects `ussd.<event>` |

USSD consumes billing's `asset.suspended`/`asset.reactivated` and Applications' `application.status_changed`. Webhooks fans out and sinks `USSD_EVENTS` (`ussd.ussd_code.>`, and the sink `ussd.ussd_session.>` and `ussd.billable_asset.>` too).

### Codes and permissions

- **VAL-4036** (409): the USSD code or channel isn't available (taken, reserved, released, or self-service closed).
- **VAL-4037** (409): the menu version can't change this way (a published version is read-only; a version using a node that isn't available yet can't be published; rollback needs an earlier published version).
- **Permissions** (task 11.4, accounts' `20261214090000`): `ussd:read` (every built-in role) and `ussd:manage` (Developer; Admin's `*`); API clients' scopes of the same names. The apps API (`/v1/ussd/tenants/{t}/apps...`) is reached through the gateway with a dashboard session or a client's token, as applications' is; an API client works with its own environment's apps. The gateway's route authenticates the gateway, not a user.

### Tables (task 11.1)

Live sessions aren't here (Redis); session events are in ClickHouse (webhooks' sink of `USSD_EVENTS`). The migration copies this block.

```sql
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
```

- **Guards:** a published menu version is never changed (a trigger refuses any update of one); a draft is published by setting its status and time together. An app's current version must be one of its own published versions (a trigger).
- **Roles:** `ussd_service` (the service's grants: updates by column, no deletes but idempotency keys) and `ussd_system` (NOLOGIN, `WITH INHERIT FALSE`): reads across clients, to find a dialled code's tenant and app at a session's start, list the free channels, and run the sweeps.
- **RLS:** the tenant policy on every client table, and `ussd_system`'s reads.

### From v3 (task 11.9)

v3's `ussd_codes`: **designed in ADR 0020** (task 11.9, your answers of 15 Dec), built with an export and v3's status values (OQ-62). `migrate-v3 ussd` runs after `applications` (ADR 0019's order), one transaction per client, silent.

| v3 | v4 | Notes |
|---|---|---|
| a channel `<parent>*<ext>` on a live parent | `codes` (`ussd_shared_channel`, one wide, `source v3`, `source_ref` v3's ID) | Its extension kept, aligned or not (11.6); one on a parent VASPRO doesn't serve is flagged |
| a dedicated code | `codes` (`ussd_code`, `source application_item`) | Linked to ADR 0018's imported item, found through Applications' `GetImportedItem(v3_source)`; no active item: flagged |
| `status` | the code's status | By `v3_ussd_statuses.csv`: `active`, `suspended` (staff's, "suspended in v3"), `reserved` (v3's pending) or `skip`; `released` refused |
| `callback_url` | an `external` app per client and URL | Its default message `menu_response`; a URL the SSRF guard refuses (http too) flagged |
| a URL on VASPRO's default menu app (`--default-menu-host`) | a `menu` app, one per code | Version 1 published: one `end` node showing `menu_response` |
| v3's staff rental debits | `billable_asset.activated` per live channel | v3's fee from `v3_fees.csv` (`ussd_channel` rows), billing from the wave's cut-over; none: flagged; dedicated codes billed by Applications |
| (none) | the USSD wallet check | The dry run flags a client with no USSD tokens and no USSD auto-buy: live sessions are charged from cut-over (11.7) |

Re-runs find codes by `(source, source_ref)` and apps by `apps.v3_source`; a changed v3 row is flagged, never moved.

### Open points

- The gateway's formats, authentication, timeout and retries (OQ-60).
- KE's values (budgets, timeouts, the per-session rate, fees, the live parent codes, the range size).
- **Input placeholders, for Phase 13** (your answer to 11.4's question): `{node_id}` in a screen replaced by that input's value, the screen's length counted with each placeholder at its input's declared `max_len`, so a published screen can never run long. Needed for confirmation screens before the `checkout` node goes live; 11.4's screens are static.

## 15. Next parts and open points

| Part | Services | Why in this order |
| --- | --- | --- |
| 2 | Billing and invoicing, Payments | Done: sections 6 and 7 |
| 3 | Messaging, USSD, Contacts and consent, Applications | The core traffic, including the ClickHouse event tables and the ops-ticket workflow. Contacts done first, for Phase 6: section 10; messaging drafted for Phase 7: section 11; applications for Phase 10: section 13; USSD for Phase 11: section 14 |
| 4 | Verify, Journeys, Surveys and rewards, Webhooks, Monitoring, sales and referrals | Built on top of Parts 1 to 3. Webhooks done first, for Phase 5: section 9 |

**Open points raised by Part 1**

- [ ] **Prices with or without VAT:** should rate cards include VAT or add it on top, per country? The model supports both; it changes the hold amount and how invoices read.
- [ ] **eTIMS for usage:** one consolidated invoice per month for usage, or one per settlement batch? To confirm with a tax adviser against KRA's rules.
- [ ] **Settlement window length:** for example 5 minutes or 1 hour. Shorter keeps balances fresher; longer writes fewer journal rows.
- [ ] **Where holds live at peak:** PostgreSQL rows as designed, or Redis with rows written in the background. Decide after load testing.
- [ ] **v3 `subscription_balance`:** confirm it is premium revenue owed to clients.
- [ ] **Old v3 API tokens:** accept them through a compatibility route during migration, and if so for how long?
- [ ] **Token expiry and refunds** (open since revision 2): `token_lots.expires_at` is ready if needed.

**Open points raised by Part 2**

- **Who sends payouts today:** v3 writes bulk\_payment\_transaction rows with a processed flag, and something outside v3 sends them. Is that a separate worker to keep, like the SMS engine, or does v4's Payments service call the rails itself, as modelled?
- **VAT on payout fees:** v3 records it as 1.6% of the fee. Confirm it should be 16%, and whether past invoices need correcting.
- **Bank payouts:** from the client's own bank account through which banks' APIs, or through an aggregator account held in the client's name?
- **Billing day and proration** (open since revision 2): one day per client, as modelled with the 1st as default, or one day for everyone?
- **Recurring top-ups:** issue them as a request to pay without VAT, as modelled, rather than as a tax invoice. To confirm with the tax adviser.
- **History depth:** how many months of v3 collections and payouts to import.
- **Balance checks:** how often to query the balance of each client's payout shortcode, within the rail's limits.
