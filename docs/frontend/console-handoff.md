# Staff console: the handoff to the frontend team

Phase 10 built the backend for VASPRO's staff console for applications (sender IDs, shortcodes and dedicated USSD codes); the screens are yours, as the portal's were. This is what each screen calls, what it must show, and what it must never do. The reference is `docs/api/applications.yaml`: every operation under `/v1/applications/staff/` is the console's. Data model §13 explains the workflow behind them.

## Calling the API

- **Not in the public spec:** staff operations are internal. Generate their types from `docs/api/applications.yaml` (`openapi-typescript docs/api/applications.yaml`), as the portal does for sign-in.
- **The token:** a VASPRO staff member's dashboard session (`Authorization: Bearer sess_…`), the same sign-in as the dashboard (track F1). Staff are granted by operations (`vaspro identity grant-staff`); anyone else is `AUTH-4025` on every staff operation. An API client's token never reaches these routes (`AUTH-4014` at the gateway).
- **Every write** takes an `Idempotency-Key`: a fresh UUID per action, **reused when retrying it**. A retry with the same key answers the first result.
- **Step-up:** rejecting, suspending and expiring a network (one at a time, in a bulk update, or by a results file with a rejection) need a fresh step-up: `AUTH-4012` means run the step-up flow and retry with the same key.
- **Errors** are `application/problem+json` with a `code` and a `detail`; show the detail. The ones staff will see:
  - `VAL-4035`: the network can't move that way now (its state), the checklist isn't done, or a bulk update or results file was refused. **The detail names every refused network**; show it whole.
  - `VAL-4000`: something was asked wrongly (a missing reason, an unknown network, a bad file).
  - `VAL-4003`: not found (an unknown or sandbox application: sandbox applications never reach staff).
- **IDs:** applications are `app_…`, as clients see them; a ticket's reference is `APP-` and six digits, which is what clients quote. Batches and notification IDs are plain UUIDs.
- **Money** is minor units with a currency code (`KES`); never floats.

## The queue

`listApplicationQueue`: live applications' open tickets, **oldest first** (the one waiting longest at the top), cursor-paged.

- **Filters:** `assignee` (the staff member's own work: their user ID), `tenant_id` (one account), `kind`, `network`, `state` (tickets with a network in that state; with `network`, that network). **`reference`** finds one ticket, open or closed: the search box for a reference a client quotes.
- Each row is a ticket with its application: show the reference, kind, account, each network's state, the assignee and how long it has waited (`opened_at`). The ticket's `timers` show each staff step's SLA: highlight one past `warn_at`, and loudly one past `breach_at`.

## A ticket

`getApplicationTicket` is the workspace for one application.

| Shows | From |
|---|---|
| The application: kind, name or preference, purpose, the documents it references, each network's state, label, options and operator reference | `application` |
| The document checklist | `checklist` |
| Notes, staff-only unless marked for the client | `notes` |
| Every move, who made it, and why | `history` |
| SLA timers per network | `timers` |
| Each live network's operator expiry date, and when its renewal fell due | `expiries` |

**Actions on the ticket:** assign it (`assignApplicationTicket`, or nobody); add a note (`addApplicationTicketNote`, about one network or all; `visible_to_client` shows it to the client, so make that a deliberate choice).

### The checklist

- One line per document the country's rules require for the kind (KE: the incorporation certificate, and for a sender ID an authorisation letter). `verified` is `null` until checked.
- `setApplicationChecklistLine` records a line: verified, or not verified **with a note saying why** (required then). The latest check is what counts.
- **Approving any network needs every line verified.** Disable approval until it is, and show what's left (the API refuses it too, `VAL-4035`, naming the lines).
- The documents themselves are the account's KYB documents: open them from the staff KYB review (accounts' `getStaffDocumentContent`) by the IDs in `application.document_ids`.

### Moving a network

Each network moves on its own; a button per network, offered only in the states where it applies (the state machine is data model §13's table).

| Action | Operation | When | Needs |
|---|---|---|---|
| Ask the operator for codes | `startApplicationSourcing` | a shortcode or USSD code, submitted | |
| Offer the operator's options | `offerApplicationOptions` | sourcing | 1 to 10 options, each code once, its fees and interval |
| File a sender ID | `startApplicationApplying` | a sender ID, submitted | its one option: the name and fees |
| Record the operator's reference | `setApplicationMnoReference` | any time | |
| Approve | `approveApplicationNetwork` | applying | the checklist done |
| Reject | `rejectApplicationNetwork` | before approval | a reason (the client is told), step-up |
| Suspend for misuse | `suspendApplicationNetwork` | active | a reason (the client is told), step-up |
| Reactivate | `reactivateApplicationNetwork` | suspended **by staff** | |
| Expire | `expireApplicationNetwork` | active or suspended | a reason (the client is told), step-up |
| Record the operator's expiry date | `setApplicationOperatorExpiry` | active or suspended | today or later |

- **The client chooses the option**, not staff: after offering, the network waits in `client_choosing`.
- **Approval** with a setup fee sends the client an invoice; the network goes live when it's paid (or lapses when the payment window passes). With no setup fee it's live at once.
- **A suspension by billing** (an unpaid invoice, the reason says so) can't be lifted here (`VAL-4035`); it lifts itself when the invoice is paid. Show which kind of suspension it is from the history's actor (`staff` or `system`).
- **Expiry is final** and stops billing after today. Confirm before sending.

## Renewals

`listApplicationRenewals`: live networks whose renewal with the operator is due (the country's renewal notice before the expiry date: KE, 30 days) and not yet renewed or expired, **soonest expiry first**.

- Renew with the operator, then record the new date (`setApplicationOperatorExpiry`): the network leaves the list.
- **On its expiry date, a network not renewed expires on its own**, and the client is told. Show the date prominently, and days left.
- A network with no expiry date recorded never expires on its own and never appears here: prompt staff to record the date when a code goes live (the ticket's `expiries` shows which have one).

## Bulk updates

`bulkUpdateApplicationNetworks`: one action on up to 100 networks across applications and accounts (a multi-select on the queue).

- Actions: `start_sourcing`, `start_applying` (each network's option), `approve`, `reject`, `suspend`, `reactivate`, `expire`, `set_mno_reference` (each network's reference). Reject, suspend and expire take one reason for all and a step-up.
- **All or nothing:** if any network can't move, none does, and the `detail` lists every refused network with why. Show that list; let staff fix or deselect those and resend (with a new key: it's a new action).
- The answer lists each network's new state.

## Operator batches

Filing many applications with an operator in one go.

1. **Create** (`createOperatorBatch`, a network and a kind): takes every live network of that kind on that operator in `applying` and not yet batched (up to 500, longest waiting first). None is `VAL-4035`. A network is in one batch only.
2. **Download the filing** (`getOperatorBatchFiling`): a CSV, a row per network: `reference, network, kind, name_or_code, purpose, account_id, operator_reference`. **These columns are a placeholder until operations give each operator's own format.** Cells a spreadsheet would run as formulas are written as text.
3. **Upload the operator's results** (`applyOperatorBatchResults`, the file as `text/csv`): header `reference,network,result,operator_reference,reason`; `result` is `approved` or `rejected` (a reason then). Applied **all or nothing**, like a bulk update: each row's operator reference recorded, then the network approved or rejected. A row for a network not in the batch, a bad file, or any network that can't move (the checklist not done, say) refuses the whole file; show the `detail`. A file with a rejection needs a step-up.
4. `listOperatorBatches` lists batches newest first, with how many networks each files and when results were last applied.

## Must never

- Show a sandbox application: they never reach staff.
- Offer approval while the checklist is open, or reactivation of billing's suspension.
- Mark a note visible to the client by default.
- Store a step-up, a token or a client's document outside the page.

## What isn't in the backend yet

- The operators' own filing formats (the CSV is a placeholder).
- Public holidays in the SLA's working days (an open point in data model §13).
- A notification to staff (email or chat) when an SLA breaches or a renewal falls due: they're events (`application.sla_crossed`, `application.renewal_due`) and alert lines for monitoring (Phase 16), shown here through the queue and the renewals list.
