# 0017. v3 billing importer (design only)

**Date:** 2026-12-08 · **Status:** accepted (design only; build it when a v3 export or an anonymised v3 copy exists)

## Context
ROADMAP task 9.11 asks for a v3 importer of invoices: open ones with their balances, paid ones as history. Data model §6's "From v3" table names the sources:

| v3 | v4 | Notes |
|---|---|---|
| `invoices` (description, amount, balance, quantity, status, service_id, payment_id, completed_on) | `invoices`, one `invoice_lines` row each | Open invoices with their unpaid balance; paid ones as read-only history; marked `pre_v4` (no tax lines) |
| `invoice_status` | payments | One per v3 payment reference |
| `client_billingmode` | `billing_profiles.mode` | Prepaid or post-paid |
| Code and sender ID fees (transactions, reference types 5 and 6) | `billable_assets` | Made by the Applications migration (Part 3), not here |

What is known of v3 (OQ-45):
- its invoices hold only sender ID fees and P2P transfer records;
- rentals were debited by staff, not invoiced;
- it had no eTIMS, numbering, dunning or PDFs;
- VAT appeared only on LPO payments.

**Phase 9's schema was written for v4's own invoices, and three of its rules don't fit v3's:**
- **Lines:** every line but a top-up needs a revenue code and a tax code, and v3 invoices have no tax.
- **Payments:** every `invoice_payments` row needs the ledger transaction that paid it, and v3's payments were never posted in v4.
- **Numbers:** invoice numbers come from the gapless series eTIMS numbering depends on.

**Three of Phase 9's sweeps would act on imported invoices wrongly:**
- **Delivery (9.10b)** would email every imported invoice, paid history included.
- **Posting (9.6)** would post a paid v3 invoice that has no ledger transaction.
- **Auto-pay (9.7)** would charge an open one at once.

There is no v3 export or anonymised copy here (OQ-02), and nothing may connect to v3 (CLAUDE.md). Your answers of 8 Dec: design it now and build it with the export, as ADRs 0009, 0011 and 0013 did, taking the seven recommendations below. The details still to confirm against the export are OQ-52.

## Decision
**A `migrate-v3 billing` subcommand.** It plans one wave of clients, prints the plan in a dry run, and writes it otherwise, one transaction per client. It runs after ADR 0009's `accounts-clients` (it needs each client's tenant and billing profile) and ADR 0011's `ledger` (it posts against `migration_clearing`) for the same wave. It can run again before cut-over to pick up v3 changes.

### Inputs
- **The v3 export, one CSV file per table**, as in ADRs 0009, 0011 and 0013, with parsing kept to one file. The columns below are assumptions, to confirm (OQ-52):
  - `invoices`: `id`, `client_id`, `service_id`, `description`, `quantity`, `amount`, `balance`, `status`, `payment_id`, `created`, `completed_on`;
  - `invoice_status`: `invoice_id`, `payment_id`, `reference`, `amount`, `paid_on`;
  - `client_billingmode`: `client_id`, `mode`.
- **`accounts.v3_client_map`** (ADR 0009) turns a v3 client into its tenant, read through accounts' app, never the table (CLAUDE.md).
- **An operator file, `invoice_services.csv`:** v3 `service_id` → a revenue code (`sender_id`, `ussd`, `shortcode`, `plan`, `sms`) or `skip`.
  - An unmapped service is flagged and its invoices aren't imported; nothing is guessed.
  - `skip` is for v3 records that aren't money a client owes VASPRO, P2P transfer records among them (their money is ADR 0011's ledger history). They're counted in the report, not imported.
- **Flags:** `--clients` (the wave), `--dry-run`.

### Post-paid clients (OQ-46)
A client whose `client_billingmode` is post-paid is **refused and flagged**: none of its invoices is imported. v4 stores a post-paid mode but nothing acts on it (ADR 0010, OQ-46), so it needs a v4 answer before it moves. **The importer is blocked for those clients until OQ-46 is answered**; it invents no answer. Prepaid clients go ahead.

### Each invoice
- **One invoice of kind `one_off`, `pre_v4` true, with one line:**
  - **its source key is `v3:<v3 invoice id>`** (the existing `UNIQUE (tenant_id, source_key)`), so a re-run finds it rather than adding another;
  - **its number is `V3-<v3 invoice id>`**, never one from the country's series, which stays gapless for v4's own documents;
  - **eTIMS `not_required`:** KRA doesn't take back-dated sales from another system, and v3 issued no eTIMS invoices;
  - **issued at v3's `created`**, period none, the currency the client's (KES), bill-to from the profile as at import;
  - **the line:** item type **`v3`** (new), the v3 description and quantity, net the v3 amount, **no tax and no tax code**, and the revenue code from the operator file. The CHECKs change at the build to: a revenue code on every line but a top-up; no tax code exactly on top-up and `v3` lines.
- **Amounts** are v3's decimals read into minor units with no float; more decimal places than KES has, a negative amount, or a balance over the amount is flagged and the invoice isn't imported.

### Open invoices (a balance above 0)
- **The ledger (your answer 1):** one `migration` posting per open invoice, **Dr the client's receivable, Cr `migration_clearing`** (ADR 0011's account), for the unpaid balance, keyed `v3_invoice:<v3 id>`, referencing the invoice. Its transaction is the invoice's `ledger_transaction_id`, so Pay now, wallet payments, card auto-pay and credit notes settle it exactly as they settle a v4 invoice.
- **What's already paid** (amount less balance) is `paid_minor`, with a `v3_invoice_payments` row per v3 payment (below); the status is `partially_paid`, or `issued` when nothing was paid.
- **Due (your answer 5):** `due_at` is **the cut-over plus the client's payment terms** in its zone (KE 7 days). `pre_v4` already lets a due date stand without delivery. Dunning then schedules it like any invoice, and its Pay now link works.
- **No delivery email per invoice and no `invoice.issued`:** delivery's sweep **skips `pre_v4`** (a change to `ListDocumentsToDeliver` at the build). Instead, **one email per client**, "your balance has moved to the new VASPRO", lists its open invoices, each with its own Pay now link, sent once after the client's transaction commits.
- **Auto-pay isn't tried at import:** `auto_pay_attempted_at` is set at import, so the client chooses how to pay. Dunning's retries (9.8) still try auto-pay at the due date and the final notice.
- **Credit notes** on a `pre_v4` invoice post **Dr `migration_clearing`**, not revenue or VAT (none was posted in v4), then Cr the receivable, and the main wallet for any part already paid, as §6's credit-note rule does. **Voiding isn't allowed** on a `pre_v4` invoice (it has no `invoice` posting to mirror): staff credit it instead.

### Paid invoices (a balance of 0)
- **Imported as `paid`, `pre_v4`, with no ledger posting (your answer 4):** the money moved in v3, and ADR 0011's opening balances already carry its effect. `paid_at` is v3's `completed_on`, no due date, never delivered, never dunned.
- **The posting sweeper skips `pre_v4`** (a change to `ListInvoicesToPost` at the build), so it never posts a paid v3 invoice.

### `billing.v3_invoice_payments` (new, at the build)
A v3 payment can't be an `invoice_payments` row, which needs its v4 ledger transaction. It gets its own table, as ADR 0011 kept v3's ledger history out of the journal:
- `id`, `tenant_id`, `invoice_id` (with `(id, tenant_id)` to the invoice), `v3_payment_id`, `reference`, `amount_minor` (> 0), `paid_at`;
- unique per invoice and v3 payment;
- RLS, insert-only for the service;
- shown on `getInvoice` beside v4's payments as `source: v3`.

### Idempotency
- A re-run finds an invoice by its source key and **checks it against v3:**
  - unchanged: skipped;
  - **paid since in v3:** its posting stays and is cleared as a v4 payment would be (a `migration` posting Dr `migration_clearing`, Cr receivable, keyed `v3_invoice_paid:<v3 id>`), with the v3 payment recorded;
  - **any other change** (amount, a balance that went up, the service): refused and flagged for the operator.
- `v3_invoice_payments` and the ledger keys skip what's already there.

### The dry run and the report
Per client, and totals:
- invoices read, open and paid, skipped (`skip` services), flagged by reason;
- post-paid clients refused (OQ-46);
- **the open total**, checked against v3's sum of balances for the client;
- **the receivable after the run** (ADR 0011's opening posting plus these), beside v3's, so nothing is counted twice (OQ-52: whether v3's `client_balance` already nets unpaid invoices);
- the emails that would go.

After a real run, the same report is read back from v4 (invoices with `pre_v4`, the receivable's balance, `v3_invoice_payments`) and must match the dry run, and the ledger's nightly rebuild (3.8) must pass.

### Personal data
The export holds billing names and emails. It stays on the operator's machine, is never committed, and is deleted after the wave. The tool logs counts and v3 IDs, never a name, email or amount per person.

### Cut-over
- **Per wave:** until a client's wave, v3 collects its invoices; after it, v4 does, and v3's open invoices for that client must be closed there at the same moment (an operator step in the runbook).
- **A re-run just before cut-over** brings in v3's last payments (above).
- **The due dates and the email start at cut-over**, never earlier, so a client isn't chased twice.

## Consequences
- 9.11 builds nothing. ROADMAP 9.11 is `[>]`, and the v3 billing dry run waits for the build, as Phases 2, 3 and 6's do.
- The build adds:
  - a billing migration: line item type `v3` and its CHECKs, `v3_invoice_payments`;
  - query changes: delivery and posting skip `pre_v4`; voiding refuses it; a credit note on it posts to `migration_clearing`;
  - an import path in billing's app writing an issued invoice with a given number, outside the series;
  - the "balance moved" email;
  - the ledger's `migration` postings on the receivable and `migration_clearing` (with ADR 0011's build);
  - the subcommand and its CSV parsing in `tools/migrate-v3`;
  - tests against fixture CSVs with made-up clients only.
- **Blocked:** post-paid clients, until OQ-46 has a v4 answer.
- **To confirm with the export (OQ-52):**
  - the tables and columns;
  - which `service_id`s are fees a client owes and which are P2P records (the operator file);
  - whether v3's statuses and balances agree (a paid invoice always has a balance of 0);
  - **whether v3's `client_balance` already nets unpaid invoices**, which would count them twice with ADR 0011's opening balance;
  - whether invoices can belong to a reseller's clients (ADR 0009's map covers them if they're keyed by client).
