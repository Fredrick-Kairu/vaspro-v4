# 0019. v3 migration waves (OD-15)

**Date:** 2026-12-10 · **Status:** accepted (the plan; Phase 18 executes it, following `docs/runbooks/cutover.md`)

## Context
ROADMAP §4.3's **OD-15** asks how v3's clients move to v4. Its default is client waves with dual running (§13), to be planned by Phase 10 and executed in Phase 18. Task 10.9 records the plan and writes the cut-over runbook's first version.

§13 already gives:
- the principles: by client in waves; reversible until confirmed; money checked to the cent; clients keep their codes and paybills;
- six per-client steps: prepare, freeze, move money, switch, watch (72 hours), confirm or roll back;
- four waves: VASPRO's own accounts, M2's beta clients, small clients, large clients one by one;
- the switch-off: 30 days with no v3 traffic.

It leaves open how far a rollback reaches once money has moved, what happens to the client's v3 account meanwhile, how resellers move, and how many clients move at once. The importers each assume a per-wave run:
- ADR 0009: accounts, users and resellers;
- ADR 0011: the ledger, and `migration_clearing`;
- ADR 0013: contacts;
- ADR 0017: billing;
- ADR 0018: applications;
- ADR 0006: v3 tokens, for 90 days after a client's migration.

Your answers of 10 Dec are OQ-58, all as recommended.

## Decision

### Dual running
- **v3 and v4 run side by side** for the whole of Phase 18. Each client is on exactly one of them at a time. **Its cut-over is the moment that changes**, recorded per client as `migrated_at` (ADR 0006's anchor).
- Nothing in v4 connects to v3 (CLAUDE.md). People do v3's steps (pausing, locking, closing invoices, rollback postings) in v3's own admin, following the runbook. v4's side is the `migrate-v3` subcommands and staff's console and CLI.

### The unit that moves
- **A client, or a reseller with all its clients (your answer 3).** ADR 0009 makes a reseller and its clients parent and child tenants, with commissions and balances crossing between them, so they move in the same wave, on the same night.
- **The unit goes in the wave of its largest member.**
- **Post-paid clients are left out** until OQ-46 has a v4 answer (ADR 0017), and their reseller's unit with them.
- **A client whose dry run still flags a record** moves only once each flag is resolved or accepted in writing by the migration lead. That includes an unmapped application status (ADR 0018).

### Waves (§13's, with sizes)
| Wave | Who | Per night | Gate to the next wave |
|---|---|---|---|
| 0 | VASPRO's own accounts | all | One week clean |
| 1 | M2's beta clients | up to 5 | Two weeks clean |
| 2 | Small clients by volume | **up to 20 (your answer 4)** | No P1 incident for a week |
| 3 | Large and payment-heavy clients | one | Each confirmed on its own |

- **"Clean":** no rollback, no P1 or P2 incident caused by the migration, and every client's balance reconciled to the cent.
- **Nights:** a cut-over night is a weekday, 22:00–02:00 EAT. It's never in the last 2 or first 3 days of a month, when billing runs, invoices go out and M-Pesa has its salary-week peaks, and never on a public holiday's eve.
- **Wave 3's order** is by risk, lowest first. Each client agrees its night with its account manager.

### Rollback (your answer 1)
**A unit is reversible until it's confirmed,** at the end of its 72-hour watch, money included:
- **Routing** is switched back to v3: the API, callbacks, C2B confirmation URLs, and the SMS engine's and USSD's routing.
- **Money:**
  - v4's closing balance, after anything spent or topped up during the watch, is computed per account;
  - **finance posts it on v3** as a staff adjustment;
  - **in v4,** a `migration` posting moves the balance back to `migration_clearing` (ADR 0011's account), so v4 ends at zero and the clearing account shows the round trip.
- **Billing:**
  - imported invoices still open are closed in v4 with credit notes, which post to `migration_clearing` (ADR 0017);
  - invoices v4 issued during the watch are credited;
  - imported live codes are released on the rollback date (ADR 0018's assets).
- **The v4 account is frozen, not deleted.** Its users can't sign in and its API clients are revoked. The data stays for the post-mortem and the next attempt, which re-runs the importers. They're idempotent and find what's there.
- **After confirm there's no rollback.** A problem is fixed forward in v4.

### The client's v3 account (your answer 2)
**From the switch, v3 is locked for the client, not changed:**
- its logins and API calls are refused with a message pointing to v4;
- its scheduled campaigns and payouts stay paused (step 2);
- its data stays as it was at the freeze.

A rollback just unlocks it. v3 tokens reach v4 through the compatibility route for 90 days (ADR 0006). After confirm, the account stays locked until v3 is archived.

### Order of the importers per unit
Each importer's dry run runs ahead of the night, then again just before it. The real runs happen on the night, after the freeze, in this order:

1. identity's users (1.13);
2. `accounts-clients` (ADR 0009);
3. `ledger` (ADR 0011);
4. `contacts` (ADR 0013);
5. `billing` (ADR 0017);
6. `applications` (ADR 0018, with `--cutover` the night's date);
7. the later phases' importers as they're built (USSD 11.9, subscriptions 12.9, paybills 13.10, surveys 14.5, chat 15.5);
8. v3 tokens (ADR 0006).

**Money is checked to the cent after the ledger and after billing.** A mismatch stops that unit's night before the switch. Once it matches, finance moves the balance out of v3 (a staff adjustment to zero), so the money is in one place only; a rollback posts v4's figure back.

### Who
- **The migration lead** runs the night and decides go, no-go and rollback.
- **Finance** checks balances and posts on v3.
- **Ops and support** lock v3, switch routing and talk to the client.
- **An engineer on call** watches v4.

The runbook names each step's owner.

## Consequences
- **`docs/runbooks/cutover.md` v1** is the procedure. Phase 18 (18.3 to 18.5) fills its open items and tests the rollback on staging.
- **Each later phase that writes an importer adds its step to the runbook,** in the same commit (11.9, 12.9, 13.10, 14.5, 15.5).
- **Built in Phase 18, not before:**
  - **a per-tenant freeze,** so a rolled-back v4 account can't sign in or call the API;
  - **the ledger's `migration` posting back to `migration_clearing`;**
  - a report that reads one unit's v4 side (counts and balances) for the checks.
  
  ADR 0011's build supplies the posting; the freeze is a small accounts change.
- **OD-15 is closed** by this ADR (§4.3).
- **Still open:**
  - **post-paid clients (OQ-46);**
  - every importer's v3 columns (OQ-02 and the importer OQs);
  - how ops lock a v3 client: a v3 flag or a support procedure, to find in v3's admin;
  - who signs off a wave's gate, as well as the migration lead.
