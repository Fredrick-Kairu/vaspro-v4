# Cut-over from v3 (v1)

How a client moves from v3 to v4. This is the procedure for ADR 0019's waves (OD-15, ROADMAP §13), and people run it.

**v4's tools never connect to v3.** Every v3 step below is done by a person in v3's own admin. Never point a v4 tool at v3's production database, and never copy a v3 credential into v4.

**v1, written 10 Dec 2026 (task 10.9).** Steps marked *(Phase N)* depend on something not built yet. Phase 18 fills them in and tests the rollback on staging (18.5). Each phase that adds an importer adds its step here in the same commit.

## Roles

| Role | Does |
|---|---|
| **Lead** | Runs the night; decides go, no-go and rollback; keeps the log |
| **Finance** | Balances to the cent; postings on v3; closing v3 invoices |
| **Ops** | Pauses and locks in v3; switches routing; operator and engine contacts |
| **Support** | Talks to the client before, during and after |
| **Engineer** | Runs the `migrate-v3` subcommands; watches v4's dashboards and alerts |

## The unit and the night

- **The unit** is a client, or a reseller with all its clients. A unit moves together, on one night.
- **Left out:** post-paid clients, until OQ-46 has an answer, and their reseller's unit with them.
- **The night:** a weekday, 22:00–02:00 EAT.
  - Never in the last 2 or first 3 days of a month, and never on a public holiday's eve.
  - Wave 0 moves all its units on one night, wave 1 up to 5 a night, wave 2 up to 20, and wave 3 one.
- **Wave gates** (move to the next wave only once these hold):

| Wave | Who | Gate |
|---|---|---|
| 0 | VASPRO's own accounts | one week clean |
| 1 | M2's beta clients | two weeks clean |
| 2 | small clients | no P1 for a week |
| 3 | large clients | each confirmed on its own |

  "Clean" means no rollback, no P1 or P2 incident caused by the migration, and every balance reconciled.

## T-14 days: plan the night

1. **Lead:** choose the night's units; for wave 3, agree the date with the client.
2. **Support:** tell each client:
   - the night;
   - what changes: the API base URL, which their old token keeps working against for 90 days (ADR 0006);
   - what they must do before it:
     - create v4 API credentials;
     - re-enter their rail credentials in v4 (paybill and Daraja; v3's aren't migrated) *(Phase 13)*;
     - give the callback URLs they'll use.
3. **Engineer:** take a fresh export or anonymised copy for the units (never v3 production directly), on the operator's machine only.

## T-7 days: dry runs

4. **Engineer:** run each importer's dry run for the units, in order:

   ```sh
   go run ./tools/migrate-v3 identity-users   --users users.csv --profiles profiles.csv --dry-run
   go run ./tools/migrate-v3 accounts-clients --clients <ids> --dry-run
   go run ./tools/migrate-v3 ledger           --clients <ids> --dry-run
   go run ./tools/migrate-v3 contacts         --clients <ids> --dry-run
   go run ./tools/migrate-v3 billing          --clients <ids> --dry-run
   go run ./tools/migrate-v3 applications     --clients <ids> --cutover <night> --staff <lead's user id> --dry-run
   go run ./tools/migrate-v3 ussd             --clients <ids> --cutover <night> --staff <lead's user id> --default-menu-host <host> --dry-run
   ```

   `identity-users` exists (1.13). The others are the ADRs' (0009, 0011, 0013, 0017, 0018, 0020) and exist once those importers are built (Phase 18's 18.1).
   *(Phases 12–15: subscriptions, paybills, surveys and chat add their dry runs here.)*
5. **Lead:** read the reports.
   - **Go only if every flagged record is resolved or accepted in writing.** That includes an unmapped v3 status (ADR 0018) and a post-paid client (ADR 0017).
   - **USSD (ADR 0020):** every client the `ussd` dry run flags "fund before cut-over" (no USSD tokens and no USSD auto-buy rule) has bought tokens or set auto-buy, or is moved to a later wave. v4 charges every live session from the first; v3 never did. Every http callback URL it lists has moved to https.
   - A unit with an open flag moves to a later night.
6. **Finance:** take each unit's expected balances from the ledger dry run, and v3's unpaid invoices from the billing dry run.

## T-1 day: confirm

7. **Support:** confirm with each client:
   - they have v4 credentials;
   - their callbacks are ready;
   - they know the 22:00 freeze.
8. **Lead:** go or no-go for each unit. Log it.

## The night

Log every step with its time and who did it. **A failed check stops that unit**: it doesn't switch, and v3 is unpaused (steps 9 and 10 undone). If the importers already wrote, its v4 tenants are frozen and their balances moved back to `migration_clearing` (rollback steps 2 and 3, with no v3 posting: v3's balance was never moved). The night's other units go on.

### Freeze (22:00)
9. **Ops, in v3:** pause the unit's scheduled campaigns and payouts. Wait for running ones to finish, or stop them, and note which.
10. **Ops, in v3:** stop the unit's new top-ups and invoice payments being taken in v3. Leave callbacks to drain for 15 minutes.

### Import
11. **Engineer:** take the final export of the unit's v3 rows, after the freeze.
12. **Engineer:** run the importers for real, in step 4's order, without `--dry-run`. Then compare each one's report with its dry run.
    - **New flags stop the unit.**
    - Expected differences are only what moved in v3 since T-7 (new contacts, payments, status changes), and the report lists them.

### Money
13. **Finance:** check, per account, to the cent:
    - **the ledger:** v4's main, bonus and commission balances equal v3's closing balances (ADR 0011);
    - **billing:** v4's open `pre_v4` invoices and their total equal v3's unpaid invoices. The receivable after the run equals v3's, so nothing is counted twice (ADR 0017, OQ-52);
    - **`migration_clearing`** moved by exactly the unit's total.

    **Any difference stops the unit.**
14. **Finance, in v3:** move each account's balance out (a staff adjustment to zero, "moved to v4"), so the money is in one place only, and close the unit's open invoices (they're v4's now; ADR 0017).

### Switch
15. **Ops, in v3:** lock the unit's accounts. Logins and API calls are refused with the message pointing to v4, and the data is left as it is.
16. **Ops and Engineer:** point the unit's traffic at v4:
    - the API: the client's base URL, and v3 tokens on the compatibility route *(Phase 18, 18.2)*;
    - the client's callback URLs (DLR, MO, USSD) in v4;
    - **SMS:** v3 stops handing off the client's messages, and v4 hands off to the engine (ADR 0014; confirm with the engine owners that nothing more changes);
    - **USSD (ADR 0020):** the VASPRO USSD gateway's owners point each of the unit's codes' callbacks at v4's route (`/v1/ussd/gateway/vaspro`), as the `ussd` report lists them; shortcode routing to v4;
    - C2B confirmation and validation URLs for the client's paybill *(Phase 13)*.
17. **Engineer:** record `migrated_at` per tenant, for ADR 0006's 90 days *(Phase 18)*.
18. **Support:** send the client the "you're on v4" message. Billing's "your balance has moved" email goes out by itself after the import (ADR 0017).

### Smoke test (before 02:00)
19. **Engineer and Support,** for each unit:
    - one sign-in;
    - one API call with the old token and one with a new one;
    - one SMS to the client's test number on each network;
    - a balance read;
    - the invoice list;
    - its sender IDs and codes present and `active`;
    - **USSD:** each imported app walked once in the simulator (a live menu as a preview), then one real dial of one code per network, charged as expected.

    A failure rolls the unit back now (below).

## Watch (72 hours)

20. **Engineer:** watch the unit's traffic, errors, delivery reports, top-ups and alerts in v4's dashboards. **Support** watches tickets.
21. **Roll back if:**
    - the client can't send or collect;
    - money is wrong;
    - or the client asks within the watch.
    
    Otherwise fix forward.

## Confirm (after 72 hours)

22. **Support:** confirm with the client, then the **Lead** marks the unit confirmed. **From here there's no rollback.**
23. **Ops:** v3 stays locked for the unit until v3 is archived. ADR 0006's 90 days run from `migrated_at`.

## Rollback (until confirmed)

Lead's decision; log why.

1. **Ops:** switch every route in step 16 back to v3, the USSD callbacks included (the gateway's owners point them back).
2. **Engineer:** freeze the unit's v4 tenants: no sign-in, and API clients revoked. **Nothing is deleted** *(Phase 18: the per-tenant freeze)*.
3. **Finance:**
   - compute each account's **v4 closing balance**, after anything spent or topped up in the watch;
   - **post it on v3** as a staff adjustment (step 14's reversed, at v4's figure);
   - in v4, a `migration` posting moves the balance back to `migration_clearing`, so v4's balance is zero *(Phase 18, with ADR 0011's build)*.
4. **Finance:** in v4, credit the open imported invoices and any invoice v4 issued during the watch. Reopen the matching invoices in v3.
5. **Engineer:** release the unit's imported live codes on the rollback date (billing stops).
6. **Ops, in v3:** unlock the accounts and unpause campaigns and payouts.
7. **Support:** tell the client.
8. **Lead:** post-mortem before the unit is tried again. A retry re-runs the importers, which find what's already in v4.

## Switch-off

When v3 has had **no traffic for 30 days** and every unit is confirmed:
- archive v3's database under the retention rules (ADR 0012, OD-23);
- decommission v3;
- close ADR 0006's compatibility route when the last client's 90 days end.

## Open items (for Phase 18)

- How ops lock a v3 client: a v3 flag or a support procedure (to find in v3's admin).
- Post-paid clients (OQ-46).
- The importers' builds and their v3 columns (OQ-02, OQ-12, OQ-21, OQ-27, OQ-52, OQ-57).
- Who signs a wave's gate besides the Lead.
- The rollback tested on staging (18.5).
