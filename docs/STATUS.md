# Build status

**Updated:** 2026-12-10
**Current phase:** Phase 10, Applications and staff console (plan agreed 2026-12-08, OQ-53).
**Current step:** Phase 10's gate run 10 Dec: `make check` (test cache cleared, 30m) and `make test-perf` (5m35s) green; the phase committed as one change. **Next:** push `p10/phase-10` and open the PR (the user confirms the merge); the staging and importer gate boxes stay open.
**Branch:** `p10/phase-10`, from `origin/main` at `c3e44d5`; not pushed. Phase 10's work (10.0 to 10.9) is committed as one change.

This file stays under 20,000 characters (`make check` fails above it). Finished detail lives in `docs/status/`; see the index at the end.

## Phase 10 tasks

The plan with each task's tests: `docs/status/phase-10.md` ("Phase 10 plan"). Each finished task's entry (tests, mutations, checks, deployment notes) is under "Done in Phase 10" there.

- [x] 10.3 State machine (`applications/domain`): every state × event × actor × kind; data model §13
- [x] 10.0 Design: the rest of §13, the pack's `applications` block, events, codes, permissions
- [x] 10.1 Migration, RLS, `applications_service`/`_system`, guards, sqlc
- [x] 10.2 Service, wizard API, KYB documents by ID, submit and withdraw, gateway route (10.2a contracts and other services; 10.2b the service)
- [x] 10.4 Ops tickets, MNO options, the client's pick, SLA timers, the sandbox sweep (10.4a domain and use cases; 10.4b API, gateway, docs run, service)
- [x] 10.5 Payment window: billing's one-off invoice, `invoice.paid` activates once, lapse credits and releases (10.5a billing; 10.5b applications; OQ-54)
- [x] 10.6 Notifications: dashboard list and mark-read, status emails (creator's address, else the billing email; actionable live moves only; at least once with retries), webhooks reading `APPLICATIONS_EVENTS` and `BILLING_EVENTS` without their dead letters (`FilterSubjects` in `platform/bus`); OQ-55
- [x] 10.7 Staff console's APIs (OQ-56): **10.7a** staff suspend, reactivate and expire; the operator's expiry date; renewal-due and expiry sweeps with `billable_asset.released`; bulk updates (≤100, all or nothing across accounts). **10.7b** document checklists required to approve, operator batches (CSV out, results CSV in), the queue's filters, `docs/frontend/console-handoff.md`
- [>] 10.8 v3 importer: **designed, not built** (ADR 0018, OQ-57): operator files map v3's statuses, networks and fees; all records, in-flight as open tickets; live codes billed from the wave's cut-over; silent. Built with v3's status values and an export
- [x] 10.9 OD-15's waves: ADR 0019 (OQ-58; a client or reseller's tree per unit; waves of all, 5, 20, 1 a night; reversible until confirmed, money included; v3 locked from the switch) and `docs/runbooks/cutover.md` v1
- [x] Gate's checks: `make check` and `make test-perf` on a quiet machine (10 Dec), the phase's one commit; the PR next
- [ ] Gate: sender ID draft → active on staging through the console (waits for a staging cluster)
- [ ] Gate: the importer maps every v3 status (waits for 10.8's build: v3's status values and an export)

## Working rules (from the user)
- **One commit per phase:** don't commit each task; keep it staged and commit the whole phase at its end, after `make check` and `make test-perf`. (The STATUS restructure of 9 Dec was committed on its own, at the user's request.)
- **No Claude attribution** in commits or PRs (no `Co-Authored-By: Claude`).
- **STATUS rides the next phase branch:** after a phase merges, its STATUS update goes on the next phase's branch, not a separate PR.
- **When a phase finishes,** move its detail from this file into `docs/status/phase-NN.md` in the same commit, and leave here only the next phase's checklist.
- **Before any push, PR or merge:** remind the user of the remotes and give the exact commands (`origin` is the working repo; `release` gets `main` only, and the user runs `git push release` themselves). Never merge without the user confirming that specific PR.
- **Each task:** plan with questions first (plan mode); tests seen failing before the code (or say so when they weren't); mutation checks after (record which survived and why); the fast check widened to whatever a shared change reaches (packs, the error catalogue, protos, testkit); gitleaks 8.30.1 through Docker from the repository root; then the task's entry in `docs/status/phase-10.md` and its line here.

## Unanswered open questions
Full text in `docs/decisions/open-questions.md`.
- **OQ-03** OIDC SSO: domain ownership, tenant binding, linking, secrets (1.15, deferred to 20.8).
- **OQ-27** v3 contacts export: tables, columns, how opt-outs were recorded (6.6's build).
- **OQ-46** Post-paid v3 clients need a v4 answer before they migrate.
- **OQ-52** v3 billing export: columns, fee services, balances netting unpaid invoices, resellers' clients (9.11's build).
- **OQ-57** v3 applications export: the status values per source, the shortcode and USSD tables, each code's recurring fee, shared sender IDs, `expires_on` (10.8's build).
- Still open inside answered questions: **OQ-08** which business registry to integrate and when; **OQ-22** the M-Pesa org-portal statement's columns; **OQ-26** the opt-out consent model is a legal call to confirm with counsel; **OQ-43** the SDKs' package names and registry accounts.

## Blockers and who they wait on
- **v3 export or anonymised copy** (OQ-02, OQ-12, OQ-21, OQ-27, OQ-52, OQ-57): the builds of 2.11, 3.10, 6.6, 9.11 and 10.8, and the v3 dry-run gate boxes of Phases 2, 3, 6 and 10. Waits on v3 access (the user).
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

## Next steps
1. Phase 10's PR: push `p10/phase-10`, open the PR, merge on your confirmation; then `git push release` (you). Then Phase 11, on a branch carrying this STATUS update.
2. Phase 9's gate: finance's sign-off; the KRA secrets; `git push release` for `c3e44d5` if not done.
3. The frontend team builds the portal from `docs/frontend/portal-handoff.md`; then Phase 8's gate.
4. Staging: a cluster and host (`docs/runbooks/staging.md`); billing and applications join staging's manifests.
5. The SDKs' package names and registry accounts (OQ-43).
6. Phase 7: 6D's format, the engine owners' captures, a v3 traffic copy.
7. Old branches on origin: `p9/phase-9` and `p2/phase-2` are merged and can go; `p3/status-merged` has a commit `main` doesn't (look before deleting).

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
- [Phase 10](status/phase-10.md): applications (current; plan and each task's entry)
- [Notes from earlier sessions](status/notes.md): lessons found while building
- [Dev environment](status/dev-environment.md): branch `ops/dev-environment` only; what runs and how it was set up
- [Open questions](decisions/open-questions.md): every OQ with its date, question and answer
