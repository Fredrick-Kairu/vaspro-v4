# 0020. v3 USSD importer (design only)

**Date:** 2026-12-15 · **Status:** accepted (design only; build it when v3's `ussd_codes` export, its status values and an anonymised copy exist)

## Context
ROADMAP task 11.9 asks for a v3 importer of USSD apps and codes. Data model §14 is the v4 side:
- **codes** are shared channels and extension ranges on VASPRO's parent codes, or dedicated codes registered from Applications;
- **apps** are menu, external or callback apps, each serving its environment's codes;
- **live sessions** are charged per session from the USSD token wallet (11.7).

What is known of v3 (from its code, OQ-59):
- **Codes:** v3's API only registers codes in `ussd_codes`: the code (e.g. `384*12`), the client, a callback URL, `menu_response`, `port_number`, and `status` (`0` is pending; the other values aren't known). A code containing `*` is a channel on a shared parent; v3's config names `309` as the default.
- **Sessions:** a separate VASPRO USSD gateway runs them. For each step it calls the code's callback URL: either the client's own app, or **VASPRO's default menu app**, which shows `menu_response`.
- **Charging:** v3 never charged per session. Rentals were staff debits (OQ-45).
- **Dedicated codes** (a code of its own, on one network) were applied for. ADR 0018 brings them in as Applications' `ussd_code` applications.

**A gap between the importers.** ADR 0018's import is silent: it writes no `application.status_changed`. But ussd registers a dedicated code only on that event (task 11.6). Left alone, no imported dedicated code would ever reach ussd.

There is no v3 export or anonymised copy here (OQ-02), and nothing may connect to v3 (CLAUDE.md), so this is the design. Your answers of 15 Dec take the four recommendations below. What to confirm against the export is listed under Consequences (OQ-62).

## Decision
**A `migrate-v3 ussd` subcommand,** following ADRs 0009, 0011, 0013, 0017 and 0018:
- it plans one wave of clients;
- `--dry-run` prints the plan, and otherwise the subcommand writes it, **one transaction per client**;
- it can run again before cut-over;
- **it runs after `applications`** (ADR 0019's order per unit, step 7), so a dedicated code's application exists, and after `billing`, so a channel's asset has a profile to bill.

### Inputs
- **The v3 export:** `ussd_codes` as one CSV file, parsed as the other importers do. The columns are assumptions, to confirm (OQ-62): `id`, `client_id`, `code`, `callback_url`, `menu_response`, `port_number`, `status`, `network_id` (if v3 has one), `created`, `updated`.
- **The maps, read through their services' apps, never their tables (CLAUDE.md):**
  - **`accounts.v3_client_map`** (ADR 0009) turns a v3 client into its tenant;
  - **Applications** answers a dedicated code's imported item (below).
- **Operator files.** Nothing is guessed in code:
  - **`v3_ussd_statuses.csv`:** `status, state`.
    - **The allowed states:** `active`, `suspended`, `reserved` or `skip`.
    - **`released` is refused,** and a file naming it is refused whole: a released code is v3's past, not a code to bring.
    - `skip` is for test and deleted rows. They're counted in the report, not imported.
  - **ADR 0018's `v3_networks.csv`:** v3 `network_code` → the pack's network, for dedicated codes.
  - **ADR 0018's `v3_fees.csv`:** gains rows with `source` `ussd_channel` (`ussd_channel, v3_id, , recurring_fee_minor, currency, interval`) for each shared channel kept.
- **Flags:**
  - `--clients` (the wave);
  - `--cutover` (the wave's cut-over date in the country's zone);
  - `--staff` (the staff member running it, recorded on suspensions);
  - `--default-menu-host` (the host of VASPRO's default menu app's URL, from ops);
  - `--dry-run`.

### Each code
- **A channel** (`<parent>*<extension>`) on one of the pack's live parent codes (OD-14) becomes a **one-wide allocation**:
  - kind `ussd_shared_channel`, `source v3`, `source_ref` v3's `id`;
  - its v3 extension, aligned to the range size or not (11.6: v3's channels keep their extensions wherever they are, even inside a block).
  - **The pool already excludes it** (11.6).
  - **A channel on another parent is flagged:** VASPRO serves no shared code there, so it can't be a channel in v4. Ops decide whether it's a dedicated code to apply for.
- **A dedicated code:** the importer asks **Applications** for the item ADR 0018 imported for it, by its `v3_source` (`ussd_code:<id>`).
  - **This is Applications' first internal gRPC API:** `GetImportedItem(v3_source)` answers the item's ID, its tenant, its network, its state and its label.
  - **An `active` or `suspended` item** is registered as the dedicated code, linked to it (`source application_item`, `source_ref` the item). Its label is normalised as 11.6's consumer does.
  - **No item, or one in any other state,** is flagged: the code isn't live in v4, so it serves nothing.
  - From then on, Applications' own events (a lapse, a withdrawal) reach it as for any dedicated code.
- **The code's state** comes from `v3_ussd_statuses.csv`:
  - **`active`** serves as soon as the gateway owners point the code's callback at v4's route (the cut-over runbook);
  - **`suspended`** is a staff suspension, by `--staff`, with the reason "suspended in v3", so staff can lift it;
  - **`reserved`** (v3's pending, unless the file says otherwise) is kept for its owner, serving nothing, until staff activate it.
  - A dedicated code's state follows its Applications item.

### Apps
- **A callback URL on another host** becomes an **external app** (v3's format passed through, 11.5's parity mode).
  - **One per client and distinct URL:** codes sharing a URL share the app.
  - Its default message is `menu_response`, and its environment is live (v3 had no sandbox).
- **A callback URL on `--default-menu-host`** (VASPRO's default menu app) becomes a **one-screen menu app, one per code**: version 1 published, holding one `end` node whose text is the code's `menu_response`. Callers see what they saw in v3, and the client can build a real menu from it.
- **Refused:**
  - **a URL the SSRF guard refuses** (11.5's `egress.CheckURL`), plain http included. The client moves to https first, and the dry run lists them early.
  - **a `menu_response` longer than a screen** by its encoding (11.4's rule).
- The app is attached to its codes in the same transaction.

### Charging (your answer 1)
- **Live sessions on imported codes are charged from cut-over, like any client's** (11.7). There is no exception in code.
- **The dry run checks each client's USSD wallet** through the ledger (`GetBalances`, `ListAutoBuyRules`):
  - **no USSD tokens and no enabled USSD auto-buy rule is flagged** "fund before cut-over";
  - the report shows the client's v3 session volume where the operator supplies v3's counts.
- **The cut-over runbook requires each flagged client** to buy tokens or set auto-buy, or staff to move the client out of the wave, before its night. Otherwise its callers would hear the unavailable message from the first session.

### Channels and billing (your answer 2)
- **Each channel imported `active` or `suspended` writes one `billable_asset.activated`** through the outbox, in its client's transaction (11.6's event):
  - asset type `ussd_code`, kind `channel`;
  - **v3's recurring fee and interval from `v3_fees.csv`;**
  - revenue code `ussd`;
  - **`billing_starts_on` is the wave's cut-over date.** v3's staff debits stand until then, and nothing is billed twice.
- **No setup fee.** Billing applies it once per source (9.3), so a re-run adds nothing.
- **A channel with no fee row, or a fee in another currency than the account's, is flagged and not imported.** No fee is assumed.
- **Dedicated codes aren't billed here:** Applications billed their item (ADR 0018).
- **`reserved` channels write no asset** until staff activate them; then 11.6's path bills them.

### Silent
The import is not a change for the client:
- no `ussd_code.status_changed`, so no webhooks;
- the outbox carries only `billable_asset.activated`;
- the wave's own message to its clients is the cut-over runbook's.

### Refused and flagged
Each is reported with its v3 IDs and a reason, and isn't imported:
- **mapping gaps:** an unmapped status or network;
- **clients:** a client not in `v3_client_map`, or outside the wave;
- **channels:**
  - a channel on a parent VASPRO doesn't serve;
  - **a channel already taken in v4** by another account, or held by two v3 clients;
  - a channel with no fee;
- **dedicated codes:** one whose Applications item isn't imported, isn't active, or is suspended;
- **apps:** a URL the guard refuses; a `menu_response` too long for a screen.

A refused code is never half imported: its app is made only if at least one of its codes is.

### Idempotency
- **A new column `apps.v3_source text UNIQUE`** (`ussd_url:<client>:<url hash>` for an external app, `ussd_menu:<code id>` for a one-screen menu) finds an app on a re-run.
- **A unique index on the codes' `(source, source_ref)`** finds the code.
- **Unchanged in v3:** skipped.
- **Changed in v3** (a status, the URL, `menu_response`): flagged for staff, never moved by a re-run. Staff change it in the dashboard or the console, recorded as theirs.
- **Before cut-over,** the operator re-runs the dry run to see what moved.

### The dry run and the report
Per client, and totals:
- v3 rows read;
- each v3 status → v4 state with its count, and the unmapped ones;
- channels, dedicated codes and reserved codes to import;
- external and one-screen menu apps to make;
- **assets to activate, with the monthly fees' total per currency;**
- **the USSD wallet check;**
- skipped, and flagged by reason.

After a real run, the same report is read back from v4 (codes and apps by `v3_source`, their states, and billing's register by source) and must match the dry run.

### Personal data
The export holds client names and their URLs. It stays on the operator's machine, is never committed, and is deleted after the wave. The tool logs counts and v3 IDs, never a name or a URL.

## Consequences
- **11.9 builds nothing.** ROADMAP 11.9 is `[>]`. **Phase 11's gate box for the importer waits for the export,** as 10.8's does.
- **The build adds:**
  - **a ussd migration:** `apps.v3_source`, and the unique `(source, source_ref)` on codes;
  - **Applications' internal gRPC API** (`proto/applications/v1`, `GetImportedItem`), its first: an internal row in the isolation contract;
  - **an import path in ussd's app** that writes codes, apps and a published version outside the apps API, with every allowed state tested against the codes' CHECKs and the exclusion constraint;
  - **the subcommand and its CSV parsing** in `tools/migrate-v3`;
  - **tests against fixture CSVs with made-up clients only,** covering:
    - every allowed state, and `released` refused whole;
    - a channel inside a block kept one-wide;
    - a channel on a foreign parent flagged;
    - a dedicated code with and without its Applications item;
    - two codes sharing one external app;
    - a default-menu code as a one-screen menu app;
    - an http URL refused;
    - a channel without a fee refused;
    - a re-run that changes nothing, and a changed v3 row flagged and not moved;
    - one asset per live channel, billing from cut-over;
    - no `ussd_code.status_changed`;
    - the wallet check flagging a client with no tokens and no auto-buy.
- **The cut-over runbook** gains a USSD step for each unit:
  - **before the night:** the wallet check;
  - **on the night:** the callbacks repointed, then a test dial;
  - **rollback:** the callbacks pointed back.
- **To confirm with the export (OQ-62):**
  - `ussd_codes`' columns and v3's status values;
  - what `port_number` is;
  - the default menu app's host;
  - whether v3 records a code's network;
  - whether v3 recorded channels' recurring fees, or only staff's debits;
  - whether clients' callback URLs are https;
  - whether a channel can be shared by clients, such as a reseller's.
