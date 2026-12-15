# Dev environment

Moved word for word from docs/STATUS.md on branch `ops/dev-environment` (10 Dec 2026), when Phase 10's short STATUS was merged in. This file exists on that branch only.

## Dev environment (2026-11-04, not a ROADMAP task)
For testers and the frontend team, at your request. It's on branch `ops/dev-environment`, off `p3/phase-3`, because it includes the ledger. Runbook: `docs/runbooks/dev-environment.md`.
- **What runs:** identity, accounts, ledger, the gateway and the fake KYC vendor, with postgres, redis, nats, SeaweedFS, ClamAV and Mailpit, on a private network (`deploy/compose/docker-compose.dev.yml`, project `vaspro-dev`).
  - **Only the gateway publishes a port** (8081).
  - Health checks use `/readyz`.
  - `make dev-up`/`dev-down`/`dev-reset`/`dev-logs`/`dev-kyc`/`dev-staff`.
  - RabbitMQ, ClickHouse and Grafana are left out (unused so far, your choice); the ledger is in, because the gateway requires its URL.
- **Images** (`deploy/docker/`): one per binary (gateway, identity, accounts, ledger, vaspro, kycvendor) plus `migrate` (goose v3.29.0 and psql). Each is a multi-stage build on `golang:1.26.10-alpine` with an `alpine:3.22` runtime, user 10001.
- **Variables:** `deploy/compose/env.example` lists every variable from the four Config structs. `deploy/compose/dev-secrets.sh` writes `.env` with fresh secrets and never overwrites one.
- **Database** (`deploy/compose/db-setup.sh`, a one-shot run before the services, safe to rerun):
  - per service, `<svc>_owner` runs the migrations (goose table `goose.<svc>_version`) and `<svc>_app` is the login role; both have search_path `<svc>,public`;
  - DML for the identity and accounts app roles, and `ledger_service` for `ledger_app`;
  - the six narrow roles `WITH INHERIT FALSE`.
  - **Found by the first run:** accounts' migrations seed built-in roles, which RLS lets only a superuser write (2.1). The tests always migrated as the superuser. So the owner roles have `BYPASSRLS`. They're used only for migrations; the app roles don't have it.
- **Fake KYC vendor:** `tools/fakes/kycvendor` gains a standalone mode (`NewStandalone`, `Handler`). Testers decide a check by our check ID through `POST /checks/{id}/decision` (or `make dev-kyc`), and `GET /checks` lists checks. `New` and the existing tests are unchanged. The command is `tools/fakes/kycvendor/cmd/kycvendor` (`serve`, `list`, `decide`).
- **One gateway behaviour change (approved):** `GATEWAY_CORS_ALLOWED_ORIGINS`, an exact-origin allow-list over the existing `httpx.CORS`. Empty means no change.
- **Tests:**
  - `TestCORS_AllowListedOrigin` and `TestCORS_EmptyAllowListChangesNothing` (integration). The first was seen failing.
    - **A test fix while writing it:** I'd assumed an OPTIONS request with no allow-list was forwarded. It's actually refused by request validation (400), and the test now pins that.
  - `TestFakeVendorProvider_TesterDecision`, seen failing (404) before the route existed.
- **Verified from a clean copy** (tracked and new files only, no `.env`): `dev-secrets.sh`, `make dev-up` (all healthy, `db-setup` exit 0), a second `dev-up` (setup reran as a no-op), then `make dev-reset` from empty volumes. Through `localhost:8081`:
  1. sign-up, email code (Mailpit API), verification, password, sign-in;
  2. create and select an account;
  3. individual KYC, decided passed by `make dev-kyc` → **Starter**;
  4. the ledger staff route: 403 AUTH-4025, then 200 after `make dev-staff`;
  5. a document upload (201, scanned and stored);
  6. a CORS preflight (204 with headers; another origin got none);
  7. `vaspro identity rotate-signing-key` (JWKS 2 keys).

  Events reached all three NATS streams, and the service logs had no errors.
- **`make check`:**
  - **The first run failed in one test:** `TestClamdScanner_AgainstRealClamAV`'s container wasn't ready after 3 attempts. My dev stack, with its own 1 GB ClamAV, was still running. It passed alone (52s) once the stack was down.
  - **The second full run was green:** lint 0 issues, the changed packages fresh, the rest cached.
  - gitleaks 8.30.1 through Docker found no leaks.
  - **Don't run `make check` while the dev stack is up on an 8 GB Docker VM.**
- **Caddy step (item 7, same branch, second commit):**
  - **Caddy (`caddy:2`)** is now the only service publishing ports: 80, 443 and 443/udp. It has volumes for `/data` and `/config`, and its `deploy/compose/Caddyfile` routes:
    - `API_DOMAIN` to the gateway, with an 11 MiB body limit (the gateway's own 10 MB + 1 MB upload limit);
    - `MAIL_DOMAIN` to Mailpit's UI behind basic auth (bcrypt hash in `.env`; `dev-secrets.sh` generates it and prints the password once).
  - The gateway's port mapping is gone; no other service had one.
  - Caddy has a fixed address (`10.213.0.10`) outside Docker's dynamic range.
  - **Gateway behaviour change (approved 4 Nov):** `GATEWAY_TRUSTED_PROXIES` (IPs or CIDRs).
    - Only when the direct peer is trusted does the gateway read `X-Forwarded-For`, right to left, skipping trusted hops. A malformed entry falls back to the peer, and empty is today's behaviour.
    - Rate limits, IP allowlists and the audit log use the result (`internal/gateway/clientip.go`).
    - Identity still records the gateway's IP for sign-ins, unchanged.
  - **Tests:** `TestResolveClientIP` (10 cases) and `TestResolveClientIP_FeedsTheIPChecks` (allowlist and rate-limit key). They were written with the code, not seen failing first. Instead, two mutations each failed them and were reverted: trusting any peer, and ignoring the resolved address.
  - **Verified from a fresh clean copy** with `api.localhost`/`mail.localhost` and Caddy's local CA:
    - every container healthy;
    - only Caddy publishes, and the gateway is unreachable on 8081;
    - HTTPS over HTTP/2, and HTTP gets a 308 redirect;
    - Mailpit gives 401 without or with a wrong password, and 200 with the right one;
    - the whole sign-up → KYC → Starter → staff → document flow over HTTPS, with codes read through Mailpit's protected API;
    - the CORS preflight through Caddy;
    - the gateway logged the host's address (`192.168.65.1`), never Caddy's, and a spoofed `X-Forwarded-For` from outside was ignored;
    - a 12 MiB body got 413 from Caddy, while 5 MiB reached the gateway.
  - **`make check`** (dev stack down): green first time. Lint 0 issues; the gateway packages fresh, the rest cached. gitleaks 8.30.1 through Docker found no leaks.
  - **Not verified here:** a public Let's Encrypt certificate, which needs real DNS and open ports on the dev host.
- **Caddy replaced by the host's nginx (5 Nov, your request; third commit).** The dev host already runs nginx on 80/443 for another project.
  - **Removed:** the caddy service, the `Caddyfile`, Caddy's volumes and fixed address, `DEV_IP_RANGE`, and the Mailpit basic-auth hash (from compose, `env.example` and `dev-secrets.sh`, which no longer needs Docker).
  - **Kept:** `GATEWAY_TRUSTED_PROXIES` (no service code changed in this step).
  - **Published:** only the gateway on `127.0.0.1:${GATEWAY_HOST_PORT:-18080}` and Mailpit's UI on `127.0.0.1:${MAILPIT_HOST_PORT:-18025}`.
  - **The address the gateway sees through the loopback port** is the subnet's first address, `10.213.0.1`. It was measured both from the Mac and from Docker's VM namespace, which stands in for a Linux host. That's now the documented `GATEWAY_TRUSTED_PROXIES` default.
  - **`deploy/nginx/vaspro-dev.conf.template`:**
    - the API server block: `client_max_body_size 11m`, `Host`, `X-Forwarded-For $remote_addr` (replaced, never appended), `X-Forwarded-Proto`;
    - the mail server block: `auth_basic` with `/etc/nginx/.htpasswd-vaspro-mail` and WebSocket upgrade headers through a map named `$vaspro_connection_upgrade`, so it can't clash with a common map name the other project may define;
    - `deploy/nginx/render.sh` fills in the two domains and the ports, and refuses bad names.
  - **Runbook rewritten** for the shared nginx: render, install, htpasswd, `nginx -t` then reload (never restart), `certbot --nginx`, then the stack. It also covers re-rendering after certbot and removal.
  - **Verified from a clean copy:**
    - only the two loopback ports are published;
    - the sign-up → KYC → Starter → staff → document flow works through `127.0.0.1:18080`, with codes from `127.0.0.1:18025`;
    - a spoofed `X-Forwarded-For` from an untrusted peer (the kyc-vendor container, `10.213.0.3`) was ignored, and the gateway logged `10.213.0.3`.
    - **A note on that last check:** from the Mac itself, requests through the loopback port arrive from the trusted `10.213.0.1`, so the host is inside the trust boundary by design. The runbook says so.
  - **The nginx site was checked against `nginx:alpine` in Docker's VM network namespace** (rendered template, an apr1 htpasswd):
    - `nginx -t` and a reload passed;
    - the API answered, and a client's fake `X-Forwarded-For` was replaced by its real address;
    - Mailpit gave 401 without or with a wrong password and 200 with the right one, and the WebSocket upgraded (101);
    - a 12 MiB body got 413.
  - **Not verified here:** certbot and the real host's nginx.
- **API reference for testers and the frontend team (5 Nov, your request; fourth commit).** `docs/api/API.md`, generated by the new `tools/apidocs` from the three OpenAPI specs and the error catalogue, so it can't drift from them.
  - **What it holds:**
    - a hand-written guide (`tools/apidocs/intro.md`): base URL, conventions, sessions, two-factor, step-up, the selected account, roles, idempotency, the problem+json shape, typical flows, and testing with the dev fakes;
    - every endpoint (84) with auth, parameters, a field table and example for the request, each success response's fields and example, and the error codes;
    - the full error catalogue.
  - **How it's built:**
    - examples come from the spec where it has one, otherwise from the schema and field names;
    - spec descriptions lose their references to tasks, OQs and design sections;
    - error codes per endpoint come from the codes the spec names, rules (session → AUTH-4010, path IDs → VAL-4003, writes → VAL-4001, account routes → AUTH-4024, staff → AUTH-4025) and a small `extraCodes` table for codes the specs don't name (for example VAL-4002 on email verification). Naming them in the specs is better; the table is a stopgap.
  - **Wiring:** `make gen` writes it, and `make gen-check` fails if it's stale. Tests: every operation gets a section, every `extraCodes` entry is a real operation and code, and the description cleaning.
  - **Spec text corrected, no contract change:**
    - `createApiClient`, `listSecurityEvents` and `createOAuthToken` said things from Phase 1 that are no longer true ("nothing enforces them", "no gateway");
    - the `sessionBearer` scheme still called itself temporary.
  - **`.gitleaks.toml`** (default rules) allowlists `docs/api/API.md` only: it repeats the specs' example tokens, which are marked `gitleaks:allow` in the specs and still scanned there.
- **Phase 3 brought in (11 Nov):** `main` (PR #5) merged into `ops/dev-environment`. The only conflict was this file: both sides added a section in the same place, and both are kept.
  - **New ledger settings** in `env.example` and the compose file:
    - `LEDGER_ACCOUNTS_GRPC_ADDR=accounts:9091` (required since 3.9);
    - `LEDGER_REBUILD_AT=21:30`;
    - `LEDGER_DEV_TOPUPS=true`: staff-only sandbox top-ups, so testers have money to buy tokens with.
  - **The runbook:** the two new narrow roles, finance leads (`grant-finance-lead`), and how testers fund a wallet.
  - **`docs/api/API.md`:** regenerated with 3.7's and 3.9's routes.
  - **Checks:** `make gen-check` is clean, the compose file renders the new variables, and gitleaks finds no leaks in the working tree.
  - **Not checked here:** a live `make dev-up` on the host.
- **Phase 4 brought in (11 Nov):** `main` (PR #6, Go 1.26.11; PR #7, Phase 4) merged into `ops/dev-environment`, and **payments added to the stack**.
  - **The merge:**
    - **one conflict,** in `internal/gateway/gateway.go`: both sides parsed a new setting in the same place, and both are kept.
    - **How the two sides combine:** 4.4's `X-Vaspro-Client-Ip` is set from `callerIP`, so behind nginx it's the client the trusted proxy names. That's what payments checks M-Pesa callbacks against. New `TestResolveClientIP_FeedsTheClientIPHeader`: through the trusted proxy, the client; from an untrusted peer, the peer; a client's own header is replaced. Mutation-checked: setting the header from the connection's address fails it.
    - **Found while merging:**
      - every Dockerfile built with `golang:1.26.10`, which `go.mod` no longer allows (the official images don't download a toolchain), so every build would have failed. All are now 1.26.11.
      - The CORS test needed payments' URL and spec, which the gateway now requires.
  - **Payments in the stack:**
    - `deploy/docker/payments.Dockerfile`;
    - the `payments` service, `payments:8084`, on Redis DB 2, which the gateway waits for;
    - `db-setup` creates `payments_owner`/`payments_app`, runs payments' migrations, and grants `payments_service` to `payments_app` (the ledger's pattern);
    - the `vaspro` tool gets payments' settings for the paybill commands.
  - **Settings** (`env.example`, compose):
    - every `PAYMENTS_*` and `GATEWAY_PAYMENTS_BASE_URL`;
    - four new 32-byte secrets that `dev-secrets.sh` generates;
    - `DARAJA_BASE_URL` defaults to Safaricom's sandbox;
    - `PAYMENTS_DARAJA_CALLBACK_CIDRS` is empty: every callback is refused until Safaricom's ranges are set;
    - **`PAYMENTS_CALLBACK_BASE_URL` has no default:** `make dev-up` stops until it's `https://<API_DOMAIN>`.
  - **`dev-secrets.sh --add-missing`** appends the settings an existing `.env` lacks, with fresh secrets, and changes no line already there. Tested on a copy: a full `.env`, a refused rerun, the payments lines added to an older `.env`, a second run adding nothing, existing lines unchanged, mode 600.
  - **The runbook:**
    - a Payments section: the paybill set-up on the sandbox, callbacks and their ranges, checkout links, reconciliation;
    - the deploy step now runs `--add-missing`;
    - roles, ports, settings, secrets and known limits.
  - **API reference:** `tools/apidocs` includes `payments.yaml`; `API.md` is regenerated.
  - **Checked:**
    - `docker compose config` with a generated `.env` (and its clear error without the callback URL);
    - **a live run of the payments slice** under a throwaway project: postgres, redis, nats, `db-setup` and payments built from these Dockerfiles. The checks:
      - `db-setup` exited 0, and a second run is clean;
      - payments was healthy;
      - the 12 tables are owned by `payments_owner`;
      - `payments_app` holds `payments_service` and is refused a DELETE on intents;
      - `mpesa_ke` was synced from the pack.
  - **Not checked:** the whole stack (identity, accounts, ledger and the gateway with payments) on the host, and any Daraja sandbox call (no credentials here).
  - **On the dev host:** `git pull`, `deploy/compose/dev-secrets.sh --add-missing`, set `PAYMENTS_CALLBACK_BASE_URL=https://<API_DOMAIN>` in `.env`, then `make dev-up`.
- **Phases 5 and 6 brought in (18 Nov):** `main` (PR #8, Phase 5; PR #9, Phase 6, merge `2767420`) merged into `ops/dev-environment`. Your call of 16 Nov: the servers are updated for both phases together.
  - **The merge,** two conflicts, each side kept:
    - `.gitleaks.toml`: this branch's allowlist for the generated `API.md` and `main`'s for the webhook test vectors (5.7), both now in the `[[allowlists]]` form; gitleaks 8.30.1 finds no leaks;
    - `internal/gateway/gateway.go`: this branch's `GATEWAY_TRUSTED_PROXIES` and `main`'s webhooks and contacts backends.
    - **Found while merging:** the CORS tests built the gateway's config without webhooks' and contacts' URLs and specs, which the gateway now requires. Both added; the gateway's tests pass.
  - **API reference** (`tools/apidocs`), two gaps:
    - **webhooks and contacts were missing.** Both are listed now, and a new test fails if any `docs/api/*.yaml` spec isn't;
    - **nullable types rendered wrong.** OpenAPI 3.1's `[array, "null"]` (identity's one-time credentials since 5.5) showed `recovery_codes` as a string, with no item rows. A new `schemaType` reads the list form, and a test covers a nullable list, a nullable list of objects and a nullable string.
    - Both tests were seen failing first. `API.md` is regenerated: all six APIs.
  - **`make check`: not green, on one test the merge doesn't touch.**
    - `TestCheckConsent_Latency` (6.5's exit-gate check) measured p95 301ms, 283ms and 265ms in three full runs, against its 200ms limit; alone it passed at 149ms.
    - Everything else passed: lint 0 issues, gen-check clean, every other package green.
    - **The machine was loaded:** a load average of 21 on 10 cores, from Spotify, Chrome, Apple Intelligence, `mobileassetd` and Spotlight, plus two other projects' containers in a restart loop, which were stopped (`docker start survey-platform-api-1 survey-platform-worker-1` brings them back).
    - **No contacts, contacts proto, contacts migration or `platform` code differs from `main`**, whose CI passed this test (PR #9), and it measured 49ms on 17 Nov.
    - **Committed as it is, your call of 18 Nov.** The next `make check` (with the stack additions below) was green, the latency test included.
    - To decide on `p7/phase-7`: moving the timing check out of the everyday `make check` into a benchmark run, so a busy machine can't fail an unrelated change.
  - **Webhooks, contacts and ClickHouse added to the stack** (a commit after the merge):
    - **images:** `deploy/docker/webhooks.Dockerfile` and `contacts.Dockerfile`; the migrate image's goose now has its ClickHouse driver;
    - **services:**
      - `clickhouse` (24.3, as the tests use);
      - `webhooks` (`webhooks:8085`, ClickHouse for the sink and reports, `WEBHOOKS_ALLOW_INSECURE_URLS=false`);
      - `contacts` (`contacts:8086`, gRPC `contacts:9093`, its own `contacts` bucket, ClamAV);
      - the gateway now waits for both, with `GATEWAY_WEBHOOKS_BASE_URL` and `GATEWAY_CONTACTS_BASE_URL`.
    - **`db-setup`:**
      - `webhooks_owner`/`webhooks_app` and `contacts_owner`/`contacts_app`, their migrations, and `webhooks_service`/`contacts_service` granted to the app roles (payments' pattern);
      - then ClickHouse's migrations when `CLICKHOUSE_URL` is set (compose sets it).
    - **Browser uploads** (contacts' signed forms):
      - object storage's S3 is published on `127.0.0.1:18333` (`OBJECT_STORAGE_HOST_PORT`), and the nginx site sends only POSTs to `https://<API_DOMAIN>/contacts/` there (21 MB, request buffering off), so no new domain or certificate is needed;
      - `render.sh` takes the origins allowed to read an upload's answer as an optional third argument. Each is checked, and they become one escaped pattern; none matches nothing.
      - Downloads still go through the gateway.
    - **Settings:**
      - `env.example` has every `WEBHOOKS_*` and `CONTACTS_*` setting, with four new 32-byte secrets and four database passwords that `dev-secrets.sh` generates;
      - **`CONTACTS_OBJECT_STORAGE_PUBLIC_ENDPOINT` (`<API_DOMAIN>`) and `CONTACTS_DOWNLOAD_BASE_URL` (`https://<API_DOMAIN>`) have no defaults:** `make dev-up` stops until they're set, as for `PAYMENTS_CALLBACK_BASE_URL`.
    - **The runbook:** the services, ports, start order, database, variables, secrets and rotation; new Webhooks and Contacts sections; and the known limits (one country, no messaging yet, ClickHouse events kept with no limit).
    - **Checked:**
      - `docker compose config` with a generated `.env`: 16 services; a clear error until each required URL is set.
      - **`dev-secrets.sh --add-missing`** on a `.env` from the previous `env.example`: 28 settings added with fresh secrets, a second run adds nothing, existing lines unchanged, mode 600.
      - **The rendered nginx site** passes `nginx -t` (nginx 1.27), with two origins and with none; a malformed origin is refused.
      - **A live run of the new slice** under a throwaway project (postgres, clickhouse, nats, object storage, clamav, `db-setup`, webhooks and contacts, built from these Dockerfiles):
        - `db-setup` ran all six services' migrations and ClickHouse's, and a second run is clean;
        - webhooks and contacts were healthy and ready, and contacts' gRPC port was listening;
        - the tables are owned by `webhooks_owner` and `contacts_owner`;
        - both app roles hold their grant role;
        - ClickHouse has `events`;
        - `contacts_app` is refused a DELETE on consent history and an UPDATE of a contact's number.
    - **Not checked:**
      - the whole stack with the gateway on the host;
      - an upload through nginx from a browser (the S3 POST through the host's nginx, with its CORS answer);
      - a webhook delivery to a public endpoint.
  - **On the dev host:**
    1. `git pull`;
    2. `deploy/compose/dev-secrets.sh --add-missing`;
    3. set `CONTACTS_OBJECT_STORAGE_PUBLIC_ENDPOINT=<API_DOMAIN>` and `CONTACTS_DOWNLOAD_BASE_URL=https://<API_DOMAIN>` in `.env`;
    4. `make dev-up`;
    5. render and install the nginx site again with the dashboard's origins, then `sudo nginx -t && sudo systemctl reload nginx` (never restart).
  - **Phases 7 and 8** (3 Dec, after PR #11 merged as `015a0a0`): `main` merged in, and messaging added to the stack.
    - **Merge conflicts, resolved:**
      - **the gateway's CORS:** Phase 8 added `GATEWAY_CORS_ORIGINS` (with `Retry-After`, `Deprecation`, `Sunset` and `Location` exposed); this branch's own `GATEWAY_CORS_ALLOWED_ORIGINS` is dropped in its favour, keeping `X-Request-Id` among the allowed headers. **The `.env` keeps its old name**: the compose file passes it to the gateway as `GATEWAY_CORS_ORIGINS`. `GATEWAY_TRUSTED_PROXIES` is kept, and `TestCORS_*` now sets the new field and messaging's settings;
      - `.dockerignore` and the Makefile's `.PHONY` take both sides; `make gen` runs both `tools/apidocs` and `tools/publicspec`;
      - `docs/api/identity.yaml` takes `main`'s public text.
    - **Messaging in the stack:**
      - `deploy/docker/messaging.Dockerfile`; `db-setup` makes `messaging_owner`/`messaging_app`, runs its migrations and grants `messaging_service`;
      - **an empty RabbitMQ** stands in for the SMS engine's broker, not published. Live sends are accepted and never handed off (`alert=sms_engine_topology_missing`), and sandbox sends work in full. **It never connects to the real engine.**
      - messaging's Redis is DB 3 (payments has DB 2); its public URL defaults to `PAYMENTS_CALLBACK_BASE_URL`; the broker URL to the dev RabbitMQ; `MESSAGING_DLR_SOURCE_CIDRS` empty refuses live reports;
      - `dev-secrets.sh` generates `MESSAGING_RECIPIENT_HASH_KEY`, `MESSAGING_DLR_TOKEN_KEY` and messaging's two passwords.
    - **Phase 8's settings:** accounts' `ACCOUNTS_LEDGER_GRPC_ADDR` and `ACCOUNTS_WEBHOOKS_GRPC_ADDR` (the go-live checklist), webhooks' `WEBHOOKS_GRPC_ADDR`, and the gateway's `GATEWAY_MESSAGING_BASE_URL` and `GATEWAY_NATS_URL` (deprecated calls); the gateway waits for messaging.
    - **A bug found by the live check, fixed: the dev images had no time-zone data.** Messaging stopped at startup (`unknown time zone Africa/Nairobi`). The same gap broke the ledger's sandbox credit (every sandbox hold) and webhooks' daily report on the server today; payments embeds its own. Every dev runtime image now installs Alpine's `tzdata`. Staging's distroless images include the data.
    - **`docs/api/API.md`** now covers the Messaging and Gateway APIs (`tools/apidocs`).
    - **The runbook:** messaging and RabbitMQ in the services, ports, start order, database and secrets; CORS's names and headers; new "Messaging" and "The developer portal's APIs" sections; known limits.
    - **Checked:**
      - `go build`, lint 0 issues, `gen-check`, `tools/apidocs` and the gateway's unit tests; the gateway's CORS, client-IP, messaging and explorer integration tests;
      - **every required setting of the eight services is set** in the compose file; `docker compose config` with a full `.env`, and both fallbacks resolving (the dev broker, the callback URL);
      - **`dev-secrets.sh --add-missing` on a `.env` from the previous `env.example`:** messaging's 17 settings and the gateway's two added with fresh secrets; a second run adds nothing; mode 600, gitignored;
      - **a live run** under a throwaway project and subnet: `db-setup` ran every schema's migrations and ClickHouse's; messaging and the ledger healthy (after the time-zone fix); messaging's tables owned by `messaging_owner`, `messaging_app` holding only `messaging_service`; the expected topology alert. Torn down after.
    - **Not checked:** the whole stack with the gateway behind the host's nginx; a sandbox send end to end through it.
  - **On the dev host** (after `git pull`):
    1. `deploy/compose/dev-secrets.sh --add-missing` (it adds messaging's settings and secrets; nothing needs a value of yours unless you want the engine owners' staging broker or their report ranges);
    2. `make dev-up` (every image rebuilds, for the time-zone data; `db-setup` adds messaging's schema);
    3. nginx needs nothing.
- **Billing on the dev environment** (8 Dec, `main` at `c3e44d5` merged in, Phase 9):
  - **the stack:** billing (`deploy/docker/billing.Dockerfile`, `billing:8088` HTTP, `billing:9095` gRPC) and Gotenberg 8.40.0 for its PDFs, neither published; `db-setup` creates `billing_owner` and `billing_app`, migrates billing and grants `billing_service`; the gateway routes `/v1/billing` (`GATEWAY_BILLING_BASE_URL`) and payments asks billing for Pay now links (`PAYMENTS_BILLING_GRPC_ADDR`); emails to Mailpit; PDFs in object storage's `billing-documents` bucket; `dev-secrets.sh --add-missing` adds the database passwords and `BILLING_ETIMS_KMS_KEY` and `BILLING_DOCUMENTS_KMS_KEY`; the ops CLI's `billing etims-init` has its settings;
  - **eTIMS: KRA's real sandbox (your call), off until its credentials exist.** Until then Kenyan rental, one-off and usage invoices stay pending eTIMS (never emailed, due or dunned); top-up requests are delivered. **KE's KRA item codes must also be real** before KRA can take an invoice; the runbook's "Billing" section has the steps;
  - **billing retries the Applications and USSD streams once a minute here** (`BILLING_STREAM_RETRY=1m`): they don't exist until Phases 10 and 11;
  - **checked here:** the compose file validates; the whole stack built and came up healthy under a throwaway project and env file (billing and Gotenberg among 19 services, `db-setup` applying billing's migration); the gateway answers `/v1/billing/...` with 401 AUTH-4010 without a session; billing's log shows only the expected eTIMS and stream warnings. Torn down after;
  - **the merge's one conflict:** the Makefile's `.PHONY` (main's `check-fast` and this branch's `dev-*` targets); `docs/api/API.md` now includes the Billing API (`tools/apidocs`);
  - **on the server:** `git pull`, `deploy/compose/dev-secrets.sh --add-missing`, `make dev-up`.
- **USSD on the dev environment** (15 Dec, `main` at `68b4344` merged in, Phase 11; PRs #14 and #15 with it):
  - **the stack:** ussd (`deploy/docker/ussd.Dockerfile`, `ussd:8090` HTTP, not published), Redis database 4; `db-setup` creates `ussd_owner` and `ussd_app`, migrates ussd and grants `ussd_service`; the gateway routes `/v1/ussd` (`GATEWAY_USSD_BASE_URL`); `dev-secrets.sh --add-missing` adds the database passwords, `USSD_NUMBER_HASH_KEY`, `USSD_SECRETS_KMS_KEY` (32-byte keys) and `USSD_GATEWAY_VASPRO_SECRETS` (hex); `USSD_ALLOW_INSECURE_URLS` stays false unless set;
  - **billing's new required `BILLING_DASHBOARD_URL`** (wallet alerts' top-up link, https only): defaults to `PAYMENTS_CALLBACK_BASE_URL` here, the dashboard not being served;
  - **every dev image builds with Go 1.26.12** (#15's security fix; they were on 1.26.11, which a `go 1.26.12` module would have had to download a toolchain for);
  - **`docs/api/API.md`** now includes the Applications and USSD APIs (`tools/apidocs`), and the ledger's Phase 11 changes;
  - **the merge:** no conflicts (Makefile, STATUS and `gateway.go` combined cleanly);
  - **checked here:** `go build`; `tools/apidocs`' tests; `gen-check`; `docker compose config` with a `.env` made by `dev-secrets.sh` from the new `env.example` (ussd's 13 settings filled, every required setting set); the ussd image builds and starts as far as its settings. **Not checked here:** the whole stack up (the server's `make dev-up` is the check);
  - **on the server:** `git pull`, `deploy/compose/dev-secrets.sh --add-missing`, `make dev-up` (`db-setup` adds the ussd schema); nginx needs nothing.

- **Real email and SMS on the dev environment** (15 Dec, your request; `ops/dev-real-providers` merged in, ahead of `main`):
  - **the rule changed** (CLAUDE.md): the dev environment may hand SMS to the production SMS engine, only to `MESSAGING_ENGINE_ALLOWLIST`'s numbers; tests and CI never do;
  - **the code** (`ops/dev-real-providers`, for its own PR to `main`): `internal/platform/mail` sends over plain SMTP, STARTTLS or implicit TLS with a login; identity, billing and applications use it (`*_SMTP_TLS`, `*_SMTP_USERNAME`, `*_SMTP_PASSWORD`); messaging's `MESSAGING_ENGINE_ALLOWLIST` refuses any other number before the engine;
  - **this branch:** the new settings in `env.example` and `docker-compose.dev.yml` (empty: Mailpit and no restriction until `.env` says otherwise); `dev-secrets.sh` leaves `*_SMTP_PASSWORD` empty instead of generating one; the runbook's "Real email and SMS" says what goes in `.env`;
  - **checked here:** `dev-secrets.sh` on the new `env.example` (SMTP passwords empty, other secrets filled); `docker compose config` with every setting filled. **Not checked here:** a real email or SMS (the server's `.env` has the credentials);
  - **on the server:** `git pull`, `deploy/compose/dev-secrets.sh --add-missing`, the `.env` lines in the runbook's "Real email and SMS", `make dev-up`.
