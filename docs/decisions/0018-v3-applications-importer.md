# 0018. v3 applications importer (design only)

**Date:** 2026-12-10 · **Status:** accepted (design only; build it when v3's status values and an export or anonymised v3 copy exist)

## Context
ROADMAP task 10.8 asks for a v3 importer of sender IDs and their networks, shortcodes and USSD codes, with v3's numeric statuses mapped to named states. Data model §13 is the v4 side: an application per request, one item per network with its own state, a ticket per application, the history insert-only and guarded.

What is known of v3:
- **Sender IDs:** the tables `sender_id`, `sender_id_setting` and `sender_id_network`; the last holds a `status` per network (`docs/reference/v3/ke-routes/README.md`, query 2). Networks are v3's `networks` table (`network_code`).
- **Shortcodes and USSD codes:** the tables aren't known.
- **The status values aren't known** for any of them (OQ-53).
- v3's rentals were debited by staff, not invoiced (OQ-45). ADR 0017 left codes' and sender IDs' fees to this importer ("made by the Applications migration").

There is no v3 export or anonymised copy here (OQ-02), and nothing may connect to v3 (CLAUDE.md). OQ-53 answered on 8 Dec: design the importer in an ADR, and build the status mapping once v3's values are supplied. Your answers of 10 Dec (OQ-57) take the four recommendations below. The details to confirm against the export are listed under Consequences.

## Decision
**A `migrate-v3 applications` subcommand,** following ADRs 0009, 0011, 0013 and 0017:
- it plans one wave of clients;
- `--dry-run` prints the plan, and otherwise the subcommand writes it, **one transaction per client**;
- it runs after ADR 0009's `accounts-clients` (each client's tenant and users) and ADR 0017's `billing` (the billing profile an asset needs) for the same wave;
- it can run again before cut-over.

### Inputs
- **The v3 export, one CSV file per table,** parsed in one file as the other importers do. The columns below are assumptions, to confirm (OQ-57):
  - `sender_id`: `sender_id`, `client_id`, `short_code` (the name), `created_by`, `created`;
  - `sender_id_setting`: `id`, `sender_id`;
  - `sender_id_network`: `id`, `settings_id`, `network_id`, `status`, `reference`, `created`, `updated`, `expires_on`;
  - `networks`: `id`, `network_code`;
  - shortcodes and USSD codes: `id`, `client_id`, `code`, `network_id`, `status`, `created`, `updated`, `expires_on`, one table each, names unknown.
- **`accounts.v3_client_map`** (ADR 0009) turns a v3 client into its tenant, and **identity's v3 user map** (1.13) turns a v3 user into a v4 user. Both are read through those services' apps, never their tables (CLAUDE.md).
- **Operator files.** Nothing is guessed in code:
  - **`v3_statuses.csv`:** `source, status, state`. The `source` is `sender_id_network`, `shortcode` or `ussd_code`; the `status` is v3's number; the `state` is a v4 state or `skip`.
    - **Only these states are allowed:** `submitted`, `applying`, `active`, `suspended`, `rejected`, `expired`, `withdrawn`.
    - **The others aren't, and a file naming one is refused whole:**
      - `draft`: v3 has no unsent wizard;
      - `sourcing_options` and `client_choosing`: they need staff's offered options, which v3 didn't record;
      - `approved_awaiting_payment`: it needs a v4 invoice;
      - `lapsed`.
    - `skip` is for rows that were never a client's request, such as test or deleted rows. They're counted in the report, not imported.
  - **`v3_networks.csv`:** v3 `network_code` → the pack's network (`SAFARICOM` …), or `skip`.
  - **`v3_fees.csv`:** `source, v3_id, network, recurring_fee_minor, currency, interval` for each live code (below).
- **Flags:** `--clients` (the wave), `--cutover` (the wave's cut-over date in the country's zone), `--staff` (the staff member running it, below), `--dry-run`.

### Each record
- **One v4 application per v3 sender ID, shortcode or USSD code,** of the matching kind, live (v3 has no sandbox), in its client's tenant, with one item per v3 network row.
  - **Sender ID:** `name` is v3's `short_code`.
  - **Code:** `preference` is the code.
  - **`purpose`** is "Imported from v3", since v3 recorded none.
  - **`document_ids`** is empty.
  - **`created_by`** is the v3 creator's v4 user, or else the account's owner. The status email (10.6) already falls back to the billing email for an ID that isn't a user.
- **The item's state comes from `v3_statuses.csv`.** An item at `applying` or later gets:
  - **one `mno_options` row,** the code itself, with no setup fee and with the recurring fee from `v3_fees.csv` for a live one;
  - **that option chosen,** as the items' CHECKs require;
  - **its label;**
  - `mno_reference` from v3's `reference`;
  - `operator_expires_on` from v3's `expires_on`. With it, renewals and expiry (10.7a) work from day one; without it, the console prompts staff to record one.
- **History:** one `state_changes` row per item, `draft` → its state, event **`imported`** (new). The guard's rule, that every change is recorded, holds.
  - **The actor:** the system, at v3's last `updated` time.
  - **Suspended items differ.** Their row is a **staff** suspension by `--staff`, with the reason "suspended in v3". The console can then lift it (10.7a lifts only staff's), and billing never mistakes it for its own.
- **`activated_at`** (`active`, `suspended`, `expired`) is v3's `updated` time, the best date v3 has.
- **The ticket:** one per application, numbered from the same sequence as v4's.
  - **Any item `submitted` or `applying`:** the ticket is open. Its checklist is unchecked, so staff verify the documents before approving, as for any application (OQ-56).
  - **SLA timers start at cut-over,** not at v3's dates, so the queue doesn't open with everything breached.
  - **Otherwise** the ticket opens and closes at import, so a client's quoted reference still finds it.

### Live codes and billing (your answer 3)
- **Each item imported `active` or `suspended` writes one `billable_asset.activated`** through the outbox, in its client's transaction. That's the same event `invoice.paid` writes (§13):
  - asset type `application_item`, source the item;
  - its kind, label and network;
  - the recurring fee and interval from `v3_fees.csv`;
  - the revenue code by kind;
  - **`billing_starts_on` is the wave's cut-over date.** Until then v3's staff debits stand, and nothing is billed twice.
- **No setup invoice:** the code was paid for in v3.
- **Billing applies it once per source** (9.3), so a re-run never adds another.
- **A suspended code is billed like any suspended asset** (OQ-47).
- **A live item with no row in `v3_fees.csv`, or a fee in another currency than the account's, is flagged, and its whole application isn't imported.** No fee is assumed.
- An account with no billing profile is refused at planning, not left for billing's dead letters.
- **Expired, rejected and withdrawn items** write no asset.

### Silent (your answer 4)
The import is not a change for the client:
- no `notifications` rows, no status emails and no `application.status_changed`, so no webhooks;
- the outbox carries only `billable_asset.activated`;
- the wave's own message to its clients is the cut-over runbook's (10.9).

### Refused and flagged
Each is reported with its v3 IDs and a reason, and isn't imported:
- **an unmapped status or network** (a status not in `v3_statuses.csv`). This is the gate's "reports any record it can't". The report lists each unmapped value with its count, so the file can be completed and the run repeated;
- a client not in `v3_client_map`, or outside the wave;
- a sender ID name not 1 to 11 characters, or a code the pack's rules for its kind refuse;
- **a code or name already active in v4 on the same network** for another account, or held by two v3 clients;
- a live item with no fee (above).

A refused item refuses its whole application, so no application arrives with some of its networks missing.

### Idempotency
- **A new column `applications.v3_source text UNIQUE`** (`sender_id:<id>`, `shortcode:<id>`, `ussd_code:<id>`) finds an application on a re-run.
- **Unchanged in v3:** skipped.
- **Changed in v3** (a status, the network rows, the reference or the expiry):
  - **an imported item never moves on a re-run.** It's flagged for staff, who make the move in the console as for any application, recorded as theirs;
  - **a new network row** is flagged the same way.
- **Before cut-over,** the operator re-runs the dry run to see what moved.

### The dry run and the report
Per client, and totals:
- v3 rows read per source;
- **each v3 status → v4 state with its count,** and the unmapped ones;
- applications and items to import per kind and state;
- tickets to open;
- **assets to activate, with the monthly fees' total per currency;**
- skipped, and flagged by reason.

After a real run, the same report is read back from v4 (applications with a `v3_source`, their items' states, open tickets, and billing's register by source) and must match the dry run.

### Personal data
The export holds client names and user IDs. It stays on the operator's machine, is never committed, and is deleted after the wave. The tool logs counts and v3 IDs, never a name.

### Not in this importer
- **The v3 route tables** (Safaricom's 6D route and case per sender, and other operators' names, in `docs/reference/v3/ke-routes/`). They're messaging's sender registration data, for Phase 12, which makes client sender IDs sendable.
- **USSD apps and menus** are 11.9's. This importer brings only the dedicated code's registration, which 11.9 links them to.
- **v3's documents:** neither this importer nor ADR 0009 brings them. An in-flight ticket's checklist is verified against the account's KYB documents in v4, which the client uploads (2.8) if it has none.

## Consequences
- 10.8 builds nothing. ROADMAP 10.8 is `[>]`. **Phase 10's gate box "the v3 importer maps every v3 status" waits for the status values and an export,** as Phases 2, 3 and 6's dry runs do.
- **The build adds:**
  - an applications migration: `v3_source` and the `imported` event;
  - an import path in applications' app that writes an application, items, option, history, ticket and asset event outside `Decide`. Every allowed target state is tested against the items' CHECKs and the history guard;
  - the subcommand and its CSV parsing in `tools/migrate-v3`;
  - tests against fixture CSVs with made-up clients only. They cover:
    - every allowed state;
    - an unmapped status reported;
    - a file naming a refused state refused whole;
    - a live item without a fee refused with its application;
    - a re-run that changes nothing;
    - a changed v3 status flagged and not moved;
    - one asset per live item, billing from cut-over;
    - no notification or `application.status_changed`.
- **To confirm with the export (OQ-57):**
  - **v3's status values** for each source, which fill `v3_statuses.csv`;
  - the shortcode and USSD code tables and every table's columns;
  - whether v3 recorded each code's recurring fee or only staff's debits, which decides where `v3_fees.csv` comes from;
  - whether a sender ID can be shared by clients, such as a reseller's;
  - whether `expires_on` exists.
