# Build status

**Updated:** 2026-12-15
**Current phase:** Phase 11, USSD gateway (plan agreed 2026-12-12, OQ-59). **Phase 10 merged to `main` 2026-12-10** (PR #13, merge `f2db654`): applications and the staff console, 10.0–10.9 (10.8 designed, not built); its gate boxes for staging (a sender ID draft → active through the console) and the v3 importer stay open. Its detail: `docs/status/phase-10.md`.
**Current step:** 11.0, 11.3, 11.1 (12 Dec), 11.2, 11.5, 11.4, 11.6 (14 Dec), 11.7, 11.8 and 11.9 (15 Dec) done. **The gate's checks ran 15 Dec:** `make check` alone green (two contract tests failed on Docker's DNS and a container start, green rerun alone) and `make test-perf` green, the new 10,000-session load test included (p99 360ms against a 5s budget); the phase committed as one change. **Next:** push `p11/phase-11` and open the PR (you confirm the merge); the staging and importer gate boxes stay open.
**Branch:** `p11/phase-11`, rebased on `origin/main` at `49cc36d` (PRs #14 and #15); not pushed. Phase 11's work (11.0 to 11.9) is committed as one change.

This file stays under 20,000 characters (`make check` fails above it). Finished detail lives in `docs/status/`; see the index at the end.

## Phase 11 tasks

The plan with each task's tests: `docs/status/phase-11.md` ("Phase 11 plan"). Each finished task's entry goes under "Done in Phase 11" there. Order: 11.0, 11.3, 11.1, 11.2, 11.5, 11.4, 11.6, 11.7, 11.8, 11.9, the gate.

- [x] 11.0 Design: data model §14 USSD, the pack's `ussd` block (per network: session timeout, response budget, per-session rate; shared parent codes, KE's live list empty until confirmed; channel and range fees; the low-balance days), events, codes, permissions
- [x] 11.3 Session engine (`ussd/domain`, pure): every state × event; budgets; failover, then the default message
- [x] 11.1 Migration, RLS, roles; live sessions in Redis; session events to ClickHouse
- [x] 11.2 The VASPRO USSD gateway's adapter (provisional, Africa's Talking's shape, until OQ-60's captures), behind an interface ready for per-operator adapters; its authentication (a secret in a header or the path, two for rotation, and/or CIDRs); the networks from the pack
- [x] 11.5 Client URL modes: external app (v3's format passed through) and developer callback (CON/END, signed); failover URL; default message; the gateway's route and its own limit; sessions swept at their timeout and recorded once; live refused (`charging_not_enabled`) until 11.7; SSRF guard, signing and GSM-7 moved to platform
- [x] 11.4 No-code builder: menu, input and validation, API call (signed JSON, branches), forward (the gateway's format, text from the forward), end; checkout, survey and reward saved but refused at publish; versions, publish, rollback, sessions pinned to their version; screens by encoding at save and publish; the apps API (`ussd:read`, `ussd:manage`) through the gateway
- [x] 11.6 Shared channels and aligned extension ranges, self-service, billed monthly, a 30-day cool-off for the previous owner; dedicated codes from Applications (labels normalised, else dead-lettered); billing's suspensions end running sessions at their next step (a Redis set, reconciled); the codes API; billing's `GetAssetStanding`
- [x] 11.7 Per-session billing: an hour's hold of the network's rate, captured once, never negative; the ledger down fails closed (`charging_failed`, paged; OQ-61). Generic for every token wallet: `wallet.low_balance` (N days of the 7-day average, once per crossing) and `wallet.empty`, hourly at most, emailed by billing to the billing address and Admins, on webhooks and every balance; a capture after expiry captured late or kept as an uncollected charge (collected later, or written off maker-checker); balances for API clients; ussd's status for the setup's auto-buy offer
- [x] 11.8 Handset simulator: sandbox sessions through the API alone, never charged; sandbox apps run for real, a live menu previewed with no URL called and no record; draft or published, named in every answer; ussd:manage, sandbox clients too (live AUTH-4016); 200 sessions a day (LIM-4507) and 60 steps a minute (RATE-4290) per account; the isolation proof names it; its frontend handoff. Promote-to-live is ROADMAP 11.10
- [>] 11.9 v3 importer: ADR 0020 (design only; built with an export, OQ-62): channels kept one wide and billed at v3's fee from cut-over, dedicated codes linked to ADR 0018's items through Applications, callback URLs as external apps (VASPRO's default menu as one-screen menus), a USSD wallet check before cut-over
- [x] Gate's checks: `make check` and `make test-perf` alone (15 Dec; the 10,000-concurrent-session load test added), the phase's one commit; the PR next
- [ ] Gate: a client builds a menu, tests it in the simulator and runs it live on a shared code in staging (waits for a staging cluster, and KE's live parent codes and fees)
- [ ] Gate: the importer maps every v3 status (waits for 11.9's build: v3's export, OQ-62)

## Working rules (from the user)
- **One commit per phase:** don't commit each task; keep it staged and commit the whole phase at its end, after `make check` and `make test-perf`. (The STATUS restructure of 9 Dec was committed on its own, at the user's request.)
- **No Claude attribution** in commits or PRs (no `Co-Authored-By: Claude`).
- **STATUS rides the next phase branch:** after a phase merges, its STATUS update goes on the next phase's branch, not a separate PR.
- **When a phase finishes,** move its detail from this file into `docs/status/phase-NN.md` in the same commit, and leave here only the next phase's checklist.
- **Before any push, PR or merge:** remind the user of the remotes and give the exact commands (`origin` is the working repo; `release` gets `main` only, and the user runs `git push release` themselves). Never merge without the user confirming that specific PR.
- **Each task:** plan with questions first (plan mode); tests seen failing before the code (or say so when they weren't); mutation checks after (record which survived and why); the fast check widened to whatever a shared change reaches (packs, the error catalogue, protos, testkit); gitleaks 8.30.1 through Docker from the repository root; then the task's entry in `docs/status/phase-NN.md` and its line here.

## Unanswered open questions
Full text in `docs/decisions/open-questions.md`.
- **OQ-03** OIDC SSO: domain ownership, tenant binding, linking, secrets (1.15, deferred to 20.8).
- **OQ-27** v3 contacts export: tables, columns, how opt-outs were recorded (6.6's build).
- **OQ-46** Post-paid v3 clients need a v4 answer before they migrate.
- **OQ-52** v3 billing export: columns, fee services, balances netting unpaid invoices, resellers' clients (9.11's build).
- **OQ-62** v3's USSD export for ADR 0020: `ussd_codes`' columns and statuses, `port_number`, the default menu app's host, networks, channel fees, https.
- **OQ-61** A deferred USSD charge when the ledger is unreachable (recorded open; revisit if `ussd_charging_failed` pages in production).
- **OQ-60** The VASPRO USSD gateway's formats: captures of a session start, input, timeout or end, a cancel; the response's markers and limits; how it authenticates, its timeout and retries, network names; what a client's URL receives (11.2, 11.5).
- **OQ-57** v3 applications export: the status values per source, the shortcode and USSD tables, each code's recurring fee, shared sender IDs, `expires_on` (10.8's build).
- Still open inside answered questions: **OQ-08** which business registry to integrate and when; **OQ-22** the M-Pesa org-portal statement's columns; **OQ-26** the opt-out consent model is a legal call to confirm with counsel; **OQ-43** the SDKs' package names and registry accounts.

## Blockers and who they wait on
- **v3 export or anonymised copy** (OQ-02, OQ-12, OQ-21, OQ-27, OQ-52, OQ-57, OQ-62): the builds of 2.11, 3.10, 6.6, 9.11, 10.8 and 11.9, and the v3 dry-run gate boxes of Phases 2, 3, 6, 10 and 11. Waits on v3 access (the user).
- **Finance:** review of Phase 3's worked examples and reversal rules; sign-off of Phase 9's sample invoices; KE's KRA item codes; DPO's and Pesapal's fee rates; VASPRO's legal name for documents.
- **KRA sandbox** (Phase 9's gate): the `KRA_SANDBOX_*` repository secrets (the user).
- **Staging cluster and host** (Phases 4, 7, 8 gates): a cluster, Safaricom's callback ranges, the SMS engine's report ranges (the user, Safaricom, the engine owners).
- **SMS engine owners:** Safaricom 6D's report format (7.9), the MANIFEST captures, ADR 0014's questions; a v3 traffic copy for the shadow run (7.14).
- **Frontend team:** the portal's screens (Phase 8's gate, `docs/frontend/portal-handoff.md`).
- **Sandbox secrets** for the nightly jobs: `DARAJA_SANDBOX_*` and the card providers' (the user).
- **Ops and finance:** KE's applications values in the pack (networks, documents, windows, SLAs) are pending their confirmation; ops also owe each operator's filing format (10.7b's CSV columns are a placeholder).
- **Frontend team:** the staff console's screens (`docs/frontend/console-handoff.md`), as well as the portal's.

## Phase gates still open from earlier phases
- Phase 0: `make up` healthy on a clean machine.
- Phase 2, 3, 6: the v3 dry runs. Phase 3: finance's review.
- Phase 4: a real Daraja sandbox top-up on staging (4.7 Airtel deferred).
- Phase 7: real SMS on staging, the shadow report, the MANIFEST rows captured; 7.9's 6D format.
- Phase 8: the portal's screens.
- Phase 9: finance's sign-off of sample invoices; KRA's sandbox accepting an invoice and a credit note.
- Phase 10: a sender ID draft → active on staging through the console; the v3 importer (10.8's build).

## Next steps
1. Push `p11/phase-11` and open the PR; you confirm the merge. Then the dev server (`ops/dev-environment`): ussd's `USSD_ACCOUNTS_GRPC_ADDR`, `USSD_BILLING_GRPC_ADDR`, `USSD_LEDGER_GRPC_ADDR`, and billing's `BILLING_DASHBOARD_URL`. Phase 12 is blocked on OD-11 (how MO reaches v4). KE's USSD fees, their VAT and the live parent codes await finance and ops.
2. `git push release` for `f2db654` if not done (you); the dev server's `make dev-up` after `d17e439`.
3. Phase 9's gate: finance's sign-off; the KRA secrets.
4. The frontend team builds the portal and the console from `docs/frontend/portal-handoff.md` and `console-handoff.md`; then Phase 8's gate.
5. Staging: a cluster and host (`docs/runbooks/staging.md`); billing and applications join staging's manifests; then Phase 10's staging box.
6. The SDKs' package names and registry accounts (OQ-43).
7. Phase 7: 6D's format, the engine owners' captures, a v3 traffic copy. The USSD gateway owners' captures (OQ-60).
8. Old branches on origin: `p10/phase-10`, `p9/phase-9` and `p2/phase-2` are merged and can go; `p3/status-merged` has a commit `main` doesn't (look before deleting).

## Decisions pending (docs/ROADMAP.md §4.3)
- OD-23 (KYB and account-record retention): default in ADR 0012; needed by Phase 17.
- None other active (OD-01 is ADR 0001, OD-16 is ADR 0006).

## Index
Read these only when a task needs that history.
- [Phase 0](status/phase-00.md): skeleton, platform packages, ADRs 0001–0005
- [Phase 1](status/phase-01.md): identity and the gateway (1.16 is in Phase 2's file)
- [Phase 2](status/phase-02.md): accounts, KYC/KYB, documents, staff review (and 1.16)
- [Phase 3](status/phase-03.md): ledger
- [Phase 4](status/phase-04.md): payments (M-Pesa STK, C2B, reconciliation, checkout)
- [Phase 5](status/phase-05.md): webhooks and ClickHouse
- [Phase 6](status/phase-06.md): uploads, contacts and consent
- [Phase 7](status/phase-07.md): messaging
- [Phase 8](status/phase-08.md): sandbox, developer docs, SDKs, staging
- [Phase 9](status/phase-09.md): billing and invoicing
- [Phase 10](status/phase-10.md): applications and the staff console
- [Phase 11](status/phase-11.md): USSD (current; plan and each task's entry)
- [Notes from earlier sessions](status/notes.md): lessons found while building
- [Dev environment](status/dev-environment.md): branch `ops/dev-environment` only; what runs and how it was set up
- [Open questions](decisions/open-questions.md): every OQ with its date, question and answer
