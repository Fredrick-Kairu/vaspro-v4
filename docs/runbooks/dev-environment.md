# Dev environment

A shared environment where testers exercise the APIs and the frontend team builds against them. It runs what's built so far: **identity**, **accounts**, the **ledger**, **payments**, **webhooks**, **contacts**, **messaging**, **billing**, **applications** and **ussd** behind the **gateway**, with a fake KYC vendor, ClickHouse for webhooks' reports and an empty RabbitMQ standing in for the SMS engine's broker, on a private Docker network.

Only three ports are published, all on the host's loopback:

- the gateway on `127.0.0.1:18080`;
- Mailpit's web UI on `127.0.0.1:18025`;
- object storage's S3 on `127.0.0.1:18333`, only for browsers' signed uploads (contacts' imports).

The host's own nginx serves them as `https://<API_DOMAIN>` and `https://<MAIL_DOMAIN>`, with Let's Encrypt certificates from certbot. Uploads use the API domain: nginx passes only POSTs to `/contacts/` (the bucket) to object storage.

**The host's nginx is shared with another project.** Treat it with care:

- add one site file and one htpasswd file, both named `vaspro`;
- always run `nginx -t` before `systemctl reload nginx`;
- **never restart nginx**, which would drop the other project's connections;
- never edit the other project's files.

This isn't staging (ROADMAP §5, OD-02; staging's manifests are `deploy/k8s`, ADR 0016): there are no real rails, no SMS engine and no real KYC vendor, and every secret is a development value.

Files:

| File | What it is |
|---|---|
| `deploy/compose/docker-compose.dev.yml` | The stack (project `vaspro-dev`) |
| `deploy/compose/env.example` | Every variable, with dev defaults and empty secrets |
| `deploy/compose/dev-secrets.sh` | Creates `deploy/compose/.env` with fresh secrets |
| `deploy/compose/db-setup.sh` | Roles, migrations and grants (the `db-setup` one-shot) |
| `deploy/docker/*.Dockerfile` | One image per binary, built from the repository root |
| `deploy/nginx/vaspro-dev.conf.template` | The two nginx server blocks |
| `deploy/nginx/render.sh` | Fills the template with the two domains, the ports and the origins allowed to upload |

`deploy/compose/docker-compose.yml` is the separate local stack for running services on your machine with `make run`. Nothing here changes it.

## First-time set-up on the dev host

You need Docker with the Compose plugin, `openssl`, `htpasswd` (`apache2-utils`), certbot with its nginx plugin, and sudo for nginx. The examples use `api.dev.example.com` and `mail.dev.example.com`.

**1. DNS.** Point both names at the host. Ports 80 and 443 are already open for the other project.

**2. Secrets and settings.** From the repository:

```sh
deploy/compose/dev-secrets.sh   # writes deploy/compose/.env; refuses to overwrite one
```

Then edit `deploy/compose/.env`:

- `PAYMENTS_CALLBACK_BASE_URL`: `https://<API_DOMAIN>`. Required: `make dev-up` stops until it's set (see "Payments").
- `CONTACTS_OBJECT_STORAGE_PUBLIC_ENDPOINT`: `<API_DOMAIN>`, with no scheme, and `CONTACTS_DOWNLOAD_BASE_URL`: `https://<API_DOMAIN>`. Both required (see "Contacts").
- `GATEWAY_CORS_ALLOWED_ORIGINS`: the frontend team's dev-server origins (see "CORS").
- `IDENTITY_WEBAUTHN_RP_ID` and `IDENTITY_WEBAUTHN_ORIGINS`: the dashboard's domain and its exact origins.
- `GATEWAY_HOST_PORT` / `MAILPIT_HOST_PORT`: only if 18080 or 18025 is taken on the host.
- `DEV_SUBNET`: only if `10.213.0.0/24` clashes with a network on the host. Then also set `GATEWAY_TRUSTED_PROXIES` to the new subnet's first address (see "Client addresses").

**3. Start the stack:**

```sh
make dev-up      # builds the images and waits until everything is healthy
curl http://127.0.0.1:18080/readyz   # ready
```

The first `make dev-up` takes several minutes: the images build, and ClamAV loads its signatures (allow about 1 GB of memory for it). Later starts are quick. The site can't serve anything until this is up, so start it before nginx.

**4. The site file.** Render it with the two names and the dashboard's origins (those allowed to upload contacts' import files, the same as `GATEWAY_CORS_ALLOWED_ORIGINS`); set the ports first if you changed them in `.env`. Then install and enable it the way this host's nginx already does it:

```sh
deploy/nginx/render.sh api.dev.example.com mail.dev.example.com https://app.dev.example.com,http://localhost:5173 > /tmp/vaspro-dev.conf
sudo install -m 644 /tmp/vaspro-dev.conf /etc/nginx/sites-available/vaspro-dev.conf
sudo ln -s /etc/nginx/sites-available/vaspro-dev.conf /etc/nginx/sites-enabled/vaspro-dev.conf
```

If the host's nginx uses `conf.d/` instead, copy the file to `/etc/nginx/conf.d/vaspro-dev.conf`. Check `ls /etc/nginx/sites-enabled /etc/nginx/conf.d`.

**5. Mailpit's password.** It lives in its own htpasswd file:

```sh
sudo htpasswd -c /etc/nginx/.htpasswd-vaspro-mail tester    # prompts for the password
sudo chown root:www-data /etc/nginx/.htpasswd-vaspro-mail     # nginx's worker group: www-data on Debian/Ubuntu, nginx on RHEL
sudo chmod 640 /etc/nginx/.htpasswd-vaspro-mail
```

- `-c` creates the file. Use it only the first time, because it overwrites.
- Without `htpasswd`, write the line yourself: `printf 'tester:%s\n' "$(openssl passwd -apr1)"`.
- Share the password with the testers. Nothing in the repository stores it.

**6. Check, then reload. Never restart.**

```sh
sudo nginx -t && sudo systemctl reload nginx
```

If `nginx -t` fails, fix or remove `vaspro-dev.conf` before anything else. Nginx keeps serving the other project with its old configuration until a reload succeeds.

**7. Certificates:**

```sh
sudo certbot --nginx -d api.dev.example.com -d mail.dev.example.com
```

Certbot adds the 443 listeners, the certificate and the HTTP-to-HTTPS redirect to `vaspro-dev.conf`, then reloads nginx itself. Its renewal timer covers these names along with the other project's.

**8. Check from outside:**

```sh
curl https://api.dev.example.com/readyz                       # ready
curl -u tester https://mail.dev.example.com/api/v1/messages   # Mailpit, after the password
```

### Changing the site file later

Re-rendering replaces certbot's 443 blocks. After installing a new render, run `nginx -t`, then `sudo certbot --nginx -d … -d …` again. Certbot reuses the existing certificate and reinstalls it, then reloads. Small changes can also be made by hand in the installed file, followed by `nginx -t` and a reload.

### Removing it

1. Delete the symlink and the site file, then the htpasswd file.
2. Run `sudo nginx -t && sudo systemctl reload nginx`.
3. Run `sudo certbot delete --cert-name api.dev.example.com`.
4. Run `make dev-down` (`$DC down -v` also deletes the data).

## Everyday commands

| Command | Does |
|---|---|
| `make dev-up` | Builds changed images, starts or updates the stack, waits for health |
| `make dev-down` | Stops it and keeps the data |
| `make dev-reset` | **Wipes all data** (database, Redis, NATS, documents, mail) and starts clean |
| `make dev-logs SVC=identity` | Follows one service's logs (omit `SVC` for all) |
| `make dev-kyc` / `make dev-kyc ID=… STATUS=…` | Lists the fake vendor's checks / decides one |
| `make dev-staff EMAIL=… BY=…` | Makes a user staff |

To deploy a new version, pull the branch, run `deploy/compose/dev-secrets.sh --add-missing`, and run `make dev-up`: changed images rebuild, `db-setup` applies any new migrations, and the changed services restart. `--add-missing` appends any setting a newer `env.example` has and `.env` lacks, with fresh secrets, and changes nothing already there; it prints the names it added, so check whether one needs a value of yours (such as `PAYMENTS_CALLBACK_BASE_URL`, or `CONTACTS_OBJECT_STORAGE_PUBLIC_ENDPOINT` and `CONTACTS_DOWNLOAD_BASE_URL`). Nginx needs nothing, unless the template changed (as it did for contacts' uploads, 18 Nov): then render and install the site again (steps 4 and 6). It returns 502 for the few seconds the gateway is restarting.

Below, `$DC` stands for `docker compose -f deploy/compose/docker-compose.dev.yml --env-file deploy/compose/.env`.

## Ports

| Published (loopback only) | Service | Served by nginx as |
|---|---|---|
| `127.0.0.1:${GATEWAY_HOST_PORT}` (18080) | gateway | `https://<API_DOMAIN>`, with an 11 MB body limit |
| `127.0.0.1:${MAILPIT_HOST_PORT}` (18025) | Mailpit web UI and API | `https://<MAIL_DOMAIN>`, with basic auth |
| `127.0.0.1:${OBJECT_STORAGE_HOST_PORT}` (18333) | object storage's S3 | `https://<API_DOMAIN>/contacts/`, POST only, 21 MB body limit, CORS for the upload origins |

Nothing else is published. Everything else is reachable only on the `vaspro-dev` network (`10.213.0.0/24`, `DEV_SUBNET`):

| Service | Address on the network | Purpose |
|---|---|---|
| gateway | `gateway:8081` | The API (`/v1/...`), `/healthz`, `/readyz` |
| identity | `identity:8080` HTTP, `identity:9090` gRPC | |
| accounts | `accounts:8082` HTTP, `accounts:9091` gRPC | |
| ledger | `ledger:8083` HTTP, `ledger:9092` gRPC | |
| payments | `payments:8084` HTTP | Top-ups, M-Pesa callbacks, reconciliation, checkout pages |
| webhooks | `webhooks:8085` HTTP, `webhooks:9094` gRPC | Clients' endpoints, deliveries, the delivery log and reports; the go-live checklist's verified-endpoint check |
| contacts | `contacts:8086` HTTP, `contacts:9093` gRPC | Contacts, groups, segments, imports, consent, preference pages (`/p/`) |
| messaging | `messaging:8087` HTTP | SMS sends, campaigns, the timeline, delivery reports (`/v1/messaging/dlr/`) |
| billing | `billing:8088` HTTP, `billing:9095` gRPC | Billing profiles, plans, subscriptions, invoices, credit notes, dunning; Pay now links (payments asks it over gRPC) |
| applications | `applications:8089` HTTP | Sender IDs, shortcodes and USSD codes: the client's wizard, staff's console APIs, notifications |
| ussd | `ussd:8090` HTTP | USSD apps and menus, codes, the handset simulator, the USSD gateway's route; per-session charging from the USSD token wallet |
| gotenberg | `gotenberg:3000` | Renders billing's invoice PDFs |
| rabbitmq | `rabbitmq:5672` | Messaging's broker stand-in; none of the engine's exchanges (see "Messaging") |
| clickhouse | `clickhouse:9000` | Every event, for webhooks' reports |
| kyc-vendor | `kyc-vendor:8090` | The fake KYC vendor |
| postgres | `postgres:5432` | One database; one schema per service |
| redis | `redis:6379` | DB 0 identity sessions, DB 1 gateway rate limits, DB 2 payments' Daraja tokens, DB 3 messaging's limits |
| nats | `nats:4222` | Event bus (JetStream) |
| object-storage | `object-storage:8333` | SeaweedFS S3: the documents, contacts and billing-documents buckets |
| clamav | `clamav:3310` | Virus scanning of documents and imports |
| mailpit | `mailpit:1025` SMTP, `mailpit:8025` UI and API | Catches all email |

The gRPC ports are plaintext and trust the caller (mTLS is Phase 17), so never publish them.

Every service has `/healthz` (the process is up; use it as a liveness probe) and `/readyz` (its dependencies are reachable). Compose's health checks use `/readyz`.

## Client addresses

The gateway rate-limits (1,200 requests a minute per IP), checks API clients' IP allowlists and logs requests by the caller's address. Behind nginx, the connection comes from Docker, not the client:

- **What the gateway sees:** a request through a published loopback port arrives from the network's first address, **`10.213.0.1`**. On a Linux host, Docker's port proxy, or its NAT when the proxy is off, forwards it from the bridge's address. Docker never gives that address to a container. This was confirmed on Docker Desktop's Linux VM (5 Nov), both from the Mac and from the VM's own network namespace: every request through `127.0.0.1:18080` logged `ip=10.213.0.1`. Check it once on the dev host, as described at the end of this section.
- **What it trusts:** `GATEWAY_TRUSTED_PROXIES=10.213.0.1`. Only from that address does the gateway believe `X-Forwarded-For`, and it reads the header from the right, skipping trusted hops.
- **What nginx sends:** `X-Forwarded-For $remote_addr`. That replaces any header the client sent, so a client can't choose its own address.
- **From inside the network,** containers such as the fake vendor connect directly from their own addresses. Any `X-Forwarded-For` they send is ignored.
- **The one gap:** anything running on the host can reach `127.0.0.1:18080` and set `X-Forwarded-For`, because it arrives from the trusted address too. The loopback binding keeps this to the host itself.
- **If `DEV_SUBNET` changes,** set `GATEWAY_TRUSTED_PROXIES` to the new first address. To check, make a request through `127.0.0.1:${GATEWAY_HOST_PORT}`, then run `make dev-logs SVC=gateway` and read the `ip=` of a request with no `X-Forwarded-For`.

Identity still records the gateway's own address for sign-ins and new-IP login alerts. It never reads the forwarded address.

## Start order

Compose enforces it with `depends_on`:

1. postgres, redis, nats, rabbitmq, object-storage, clamav, clickhouse, mailpit and gotenberg become healthy;
2. `db-setup` runs once and must exit 0;
3. identity, accounts, ledger, payments, webhooks, contacts and messaging start; each waits for its own infrastructure and reports ready; billing starts once identity, accounts and the ledger are ready; applications once identity, accounts and billing are; ussd once accounts, the ledger and billing are;
4. the gateway starts once all ten are ready, and the kyc-vendor starts alongside it.

Identity and accounts dial each other's gRPC lazily, so neither waits for the other; payments, webhooks, contacts and messaging dial theirs lazily too, and so does accounts' go-live checklist (the ledger and webhooks). Webhooks waits for each service's event stream to exist, retrying, so start order doesn't matter there. The host's nginx is independent and only needs the two loopback ports.

## Database

`db-setup` runs as the PostgreSQL superuser and can be run again safely. For each of `identity`, `accounts`, `ledger`, `payments`, `webhooks`, `contacts`, `messaging`, `billing`, `applications` and `ussd`, it creates:

- `<svc>_owner`: runs the goose migrations, so it owns the schema and its tables. It has `CREATEROLE`, because the migrations create their own narrow roles, and `BYPASSRLS`, because migrations seed rows no tenant may write (accounts' built-in roles). Nothing else connects as it.
- `<svc>_app`: the service's login role. It owns nothing, so row-level security and the ledger's grants bind it.

Both roles have `search_path = <svc>, public`, and the connection URLs also set it. Goose records each service's progress in `goose.<svc>_version`.

Grants made after the migrations:

- identity and accounts: DML on every table and sequence in their schema, plus default privileges, so new migrations' tables are covered.
- ledger: `ledger_app` is granted `ledger_service`. The ledger's migrations already give that role exactly what the service may do: no UPDATE or DELETE on the journal, and no writes to `balance_minor`.
- payments: `payments_app` is granted `payments_service`, in the same way: its updates are limited to status and posting columns, and it deletes nothing but idempotency keys.
- webhooks, contacts and messaging: `webhooks_app`, `contacts_app` and `messaging_app` are granted `webhooks_service`, `contacts_service` and `messaging_service`, in the same way. For example, contacts' consent history is insert-only, and a contact's number is never rewritten.
- These narrow roles, `WITH INHERIT FALSE`, reached only through `SET ROLE` inside `WithRoleTx`:
  - for `identity_app`: `identity_token_exchange` and `identity_sso_domain_lookup`;
  - for `accounts_app`: `accounts_membership_lookup`, `accounts_kyc_webhook`, `accounts_registration_lookup` and `accounts_staff_review`.

  The ledger's `ledger_system`, `ledger_price_review`, `ledger_settlement`, `ledger_reversal_review` and `ledger_audit` reach `ledger_app` through `ledger_service`; payments' `payments_system` and `payments_operations` reach `payments_app` through `payments_service`; and `webhooks_system`, `contacts_system` and `messaging_system` reach their app roles the same way.

Then ClickHouse's migrations (webhooks' `events` table), as ClickHouse's own user; goose records them in ClickHouse's `goose_db_version`.

To look at the data: `$DC exec postgres psql -U vaspro`, or `$DC exec clickhouse clickhouse-client --user vaspro --password vaspro` for events.

## Variables

All of them are in `deploy/compose/env.example`, grouped by service with what each one does. They come from each service's `Config` struct (`internal/<svc>/<svc>.go`). The ones you're likely to change:

| Variable | Default | Notes |
|---|---|---|
| `GATEWAY_HOST_PORT` / `MAILPIT_HOST_PORT` | `18080` / `18025` | The loopback ports. Render the nginx site with the same values |
| `DEV_SUBNET` | `10.213.0.0/24` | The private network |
| `GATEWAY_TRUSTED_PROXIES` | `10.213.0.1` | The first address of `DEV_SUBNET` (see "Client addresses") |
| `GATEWAY_CORS_ALLOWED_ORIGINS` | `http://localhost:3000,http://localhost:5173` | See below |
| `PAYMENTS_CALLBACK_BASE_URL` | (none; required) | `https://<API_DOMAIN>`: M-Pesa calls back on it, and checkout links point at it |
| `DARAJA_BASE_URL` | `https://sandbox.safaricom.co.ke` | Safaricom's Daraja sandbox |
| `PAYMENTS_DARAJA_CALLBACK_CIDRS` | empty | Safaricom's callback ranges; empty refuses every M-Pesa callback (see "Payments") |
| `CONTACTS_OBJECT_STORAGE_PUBLIC_ENDPOINT` | (none; required) | `<API_DOMAIN>`, no scheme: where browsers post signed upload forms. It's in the signature, so it must be exactly the host they use |
| `CONTACTS_DOWNLOAD_BASE_URL` | (none; required) | `https://<API_DOMAIN>`: download links and preference pages (`/p/<token>`) |
| `OBJECT_STORAGE_HOST_PORT` | `18333` | The loopback port for uploads. Render the nginx site with the same value |
| `WEBHOOKS_ALLOW_INSECURE_URLS` | `false` | Keep false: endpoints must then be public HTTPS (see "Webhooks") |
| `IDENTITY_WEBAUTHN_RP_ID` | `localhost` | The dashboard's domain. Passkeys only work on it or its subdomains |
| `IDENTITY_WEBAUTHN_ORIGINS` | the two localhost origins | The dashboard's exact origins, comma-separated |
| `IDENTITY_GOOGLE_*` | empty (off) | Google sign-in needs a Google OAuth client, and a redirect URL registered with Google |
| `LEDGER_SETTLEMENT_WINDOW` | `5m` | How often usage settles |
| `LEDGER_REBUILD_AT` | `21:30` | The nightly rebuild check, HH:MM UTC |
| `LEDGER_DEV_TOPUPS` | `true` | Staff-only sandbox top-ups (`/v1/ledger/staff/dev-top-ups`). Only ever true here |
| `KYCVENDOR_PUBLIC_URL` | `http://kyc-vendor:8090` | Base of the "hosted flow" link `createKycCheck` returns |

The database URLs aren't in `.env`: compose builds them from the `*_DB_PASSWORD` values. Keep those passwords URL-safe (`dev-secrets.sh` uses hex).

Secrets in `.env`, all generated by `dev-secrets.sh`:

- the fourteen database passwords;
- the identity keys `IDENTITY_TOTP_KMS_KEY`, `IDENTITY_SIGNING_KEYS_KMS_KEY` and `IDENTITY_CHALLENGE_SIGNING_KEY`;
- `ACCOUNTS_DOCUMENTS_KMS_KEY`;
- `ACCOUNTS_KYC_WEBHOOK_SECRET`, which the fake vendor shares;
- payments' `PAYMENTS_CREDENTIALS_KMS_KEY`, `PAYMENTS_CALLBACK_SECRET`, `PAYMENTS_CHECKOUT_SECRET` and `PAYMENTS_CREDENTIAL_FINGERPRINT_KEY` (the last only the `vaspro` CLI uses);
- webhooks' `WEBHOOKS_SECRETS_KMS_KEY` and `WEBHOOKS_SECRET_FINGERPRINT_KEY`;
- contacts' `CONTACTS_FILES_KMS_KEY` and `CONTACTS_DOWNLOAD_KEY`;
- messaging's `MESSAGING_RECIPIENT_HASH_KEY` and `MESSAGING_DLR_TOKEN_KEY`.

The keys are base64 of 32 random bytes. `.env` is gitignored: never commit it, and don't reuse its values anywhere else. Mailpit's password isn't in `.env`; it's in nginx's htpasswd file.

### CORS

`GATEWAY_CORS_ALLOWED_ORIGINS` lists the exact browser origins (scheme, host and port) allowed to call the API: the dashboard's and the developer portal's. There are no wildcards. The gateway's own setting is `GATEWAY_CORS_ORIGINS` (Phase 8); the compose file passes this `.env` value to it under that name, so existing `.env` files keep working. Listed origins get `Access-Control-Allow-Origin` echoed back, and their preflights are answered with:

- methods GET, POST, PUT, PATCH and DELETE;
- headers `Authorization`, `Content-Type`, `Idempotency-Key` and `X-Request-Id`;
- `Retry-After`, `Deprecation`, `Sunset` and `Location` readable by the page;
- a 10-minute max age.

Any other origin gets no CORS headers, so the browser blocks it. When the variable is empty, the gateway adds no CORS headers at all, and an OPTIONS request is refused by request validation (400) as before. The gateway handles CORS itself, so the nginx site adds no CORS headers.

Add the frontend team's dev-server origins, then run `make dev-up` to restart the gateway. The API is cookieless (sessions are bearer tokens), so there are no credentialed CORS requests.

## Testing the flows

**Email.** Sign-up, password set and reset, and email step-up send 6-digit codes. Mailpit catches every message: open `https://<MAIL_DOMAIN>` and sign in as `tester`. Scripts can use its API with the same login:

```sh
curl -u tester:<password> "https://<MAIL_DOMAIN>/api/v1/search?query=to:someone@example.com"  # newest first
curl -u tester:<password> "https://<MAIL_DOMAIN>/api/v1/message/<ID>"
```

On the host itself, `http://127.0.0.1:18025` reaches Mailpit without the password.

**Sign-up to an account:**

1. `POST /v1/auth/signups` → the code by email → `POST /v1/auth/email-verifications`.
2. `POST /v1/auth/password-resets` → code → `POST /v1/auth/password-reset-confirmations`.
3. `POST /v1/auth/sessions` returns a `session_token`; send it as `Authorization: Bearer …`.
4. `POST /v1/accounts/tenants`, then `PUT /v1/auth/sessions/current/tenant`.

Every write needs an `Idempotency-Key` header. The contracts are `docs/api/{identity,accounts,ledger,payments}.yaml`.

**KYC.** After `POST /v1/accounts/tenants/{id}/kyc-checks`, the check is pending until the fake vendor decides it:

```sh
make dev-kyc                                   # list checks: reference (our check ID), provider_ref, status
make dev-kyc ID=<check id> STATUS=passed       # or review, failed, expired
```

The vendor posts a signed webhook to accounts through the gateway. A passed individual check moves a sandbox account to Starter. The fake keeps its checks in memory, so after it restarts, a check started earlier can't be decided: start a new one.

**Staff.** Staff are granted by an operator, never through the API:

```sh
make dev-staff EMAIL=<user's email> BY=<your name>
$DC run --rm vaspro identity revoke-staff -by <your name> <email>
```

Staff can then use `/v1/accounts/staff/...` (the KYB review queue, tier changes, resellers) and `/v1/ledger/staff/...` (token prices, reversals, dev top-ups). Approving a token price or a reversal needs a second staff member (maker-checker) and a fresh step-up.

**Finance leads** approve reversals of KES 2,000 or more. A staff member is made one by an operator:

```sh
$DC run --rm vaspro identity grant-finance-lead -by <your name> <email>
$DC run --rm vaspro identity revoke-finance-lead -by <your name> <email>
```

**Money for testing.** M-Pesa top-ups need VASPRO's paybill set up against the Daraja sandbox (see "Payments"). Until then, staff credit a client's main wallet from the sandbox rail with `POST /v1/ledger/staff/dev-top-ups`; the client then buys tokens through `/v1/ledger/tenants/{tenantId}/token-purchases`, which needs a token price (list or deal) for the service first.

**Documents** (KYB) are scanned by ClamAV, encrypted, and stored in SeaweedFS. Uploads are capped at 10 MB, as PDF, JPEG or PNG. Nginx refuses any request body over 11 MB (`client_max_body_size 11m`, the gateway's own largest limit) with its plain 413 page, not the API's problem+json. The gateway answers anything smaller itself (VAL-4008 for a file over 10 MB).

## Payments

Payments runs from the start, but takes no M-Pesa money until VASPRO's paybill is set up. Until then, `GET /v1/payments/tenants/{tenantId}/topup-details` and new top-ups answer PAY-6507, and dev top-ups (above) are the way to fund a wallet.

**VASPRO's paybill on the Daraja sandbox.** With the sandbox app's consumer key and secret, its shortcode and passkey (from Safaricom's developer portal), a staff member (`-by`) runs:

```sh
$DC run --rm vaspro payments add-rail-account -by <staff email> -rail mpesa_ke -number <shortcode> -name "VASPRO (sandbox)"
printf '%s' '<consumer key>'    | $DC run --rm -T vaspro payments set-rail-credential -by <staff email> -account <id> -kind app_key
printf '%s' '<consumer secret>' | $DC run --rm -T vaspro payments set-rail-credential -by <staff email> -account <id> -kind app_secret
printf '%s' '<passkey>'         | $DC run --rm -T vaspro payments set-rail-credential -by <staff email> -account <id> -kind passkey
$DC run --rm vaspro payments verify-rail-account -by <staff email> -account <id>
$DC run --rm vaspro payments register-c2b -by <staff email> -account <id>
```

Each secret is read from stdin (`-T`), never from the command line. Check each command's flags with `$DC run --rm vaspro payments`. A leading space keeps a line out of most shells' history. `verify-rail-account` makes a real OAuth call to the sandbox; the passkey is proven only by the first STK push.

**Callbacks.** Safaricom calls `https://<API_DOMAIN>/v1/payments/callbacks/...`. Nginx passes the caller's address and the gateway trusts it (see "Client addresses"). Payments then accepts only addresses in `PAYMENTS_DARAJA_CALLBACK_CIDRS`. Put Safaricom's published callback ranges there, from their documentation. They aren't in the repository. Empty, the default, refuses every callback: an STK top-up then waits, and the sweep's query finds a failure but never credits a payment (STATUS 4.4).

**Checkout links** (`POST /v1/payments/tenants/{tenantId}/checkout-links`) open at `https://<API_DOMAIN>/pay/<token>`, through the gateway with no session.

**Reconciliation.** Staff upload a day's org-portal CSV with `POST /v1/payments/staff/statement-imports` (up to 10 MB, within nginx's limit). The CSV's columns are still assumed (OQ-22). An unimported day raises `recon.statement_missing` at noon the next day; in this environment that's just an event.

## Webhooks

Clients register endpoints under `/v1/webhooks/tenants/{tenantId}/endpoints` (step-up and `credentials:manage`). The secret `whsec_…` is shown once.
- **Verification:** a new endpoint must echo a signed challenge (`…/verification`) before anything is delivered.
- **Endpoints must be public HTTPS.** `WEBHOOKS_ALLOW_INSECURE_URLS=false` refuses `http://` and private, loopback and link-local addresses, so an endpoint inside the dev network can't be used. Testers use a public HTTPS receiver; the verification snippets in `docs/webhooks/verify/` check the signatures.
- **The delivery log** (`…/deliveries`) shows every attempt and its answer, and a delivery can be replayed. Retries back off from 30 seconds to 24 hours, 11 attempts in all, and an endpoint failing for 72 hours is disabled.
- **Reports:** `GET …/reports/daily-activity?from&to` (`billing:read`) reads ClickHouse, in the account's country's time zone.

## Contacts

Contacts, attributes, groups, segments, consent and suppressions are under `/v1/contacts/tenants/{tenantId}/` (`contacts:read` or `contacts:manage`).

**Imports**, from CSV or XLSX of at most 20 MB:
1. `POST …/imports` returns a signed upload form; the browser posts the file to its `url` (`https://<API_DOMAIN>/contacts/`) with the form's fields, and must do so within 15 minutes;
2. `POST …/imports/{id}/upload-confirmation`;
3. contacts scans it with ClamAV, encrypts it, and processes it in the background. `GET …/imports/{id}` shows progress, and `…/errors` the rejected rows.
- **The file and its error report are deleted 2 days after the import finishes;** the import, its counts and its errors stay.
- From a script, post the form with curl, one `-F` per field, then `-F file=@contacts.csv` last.

**Preference pages** (`POST …/preference-links`) open at `https://<API_DOMAIN>/p/<token>`, through the gateway with no session, like checkout pages.

## Messaging

SMS sends, batches, campaigns and each message's timeline are under `/v1/messaging/tenants/{tenantId}/` (a dashboard session, or an API client's token with `sms:send` or `sms:read`).

- **Sandbox** (a sandbox API client, or the developer portal's explorer token) works in full: send to the reserved numbers `+254700000001`–`099`, and the simulator delivers, fails or delays each as `packs/ke/sandbox.yaml` scripts, charging the account's monthly sandbox credit ("KES (test)"). The developer site's sandbox guide has the table.
- **Live sends**, by default, are accepted and held, but stay `accepted`: the dev RabbitMQ has none of the SMS engine's exchanges, so messaging logs `alert=sms_engine_topology_missing` every `MESSAGING_ENGINE_RETRY` and never hands off. They expire at 48 hours and their holds are released. To send real SMS, see "Real email and SMS" below.
- **Delivery reports** come back to `https://<API_DOMAIN>/v1/messaging/dlr/…`. With `MESSAGING_DLR_SOURCE_CIDRS` empty, every live report is refused; sandbox reports don't use that route.

## Real email and SMS

Decided 15 Dec 2026 (CLAUDE.md): the dev environment may send real email through v3's mail relay and real SMS through the production SMS engine, **SMS only to the numbers on `MESSAGING_ENGINE_ALLOWLIST`**. Tests and CI never do. Every value below goes in `deploy/compose/.env` on the dev host only, never in git.

**1. Get the new settings.** After pulling this branch, `deploy/compose/dev-secrets.sh --add-missing` appends `*_SMTP_TLS`, `*_SMTP_USERNAME`, `*_SMTP_PASSWORD` (identity, billing, applications) and `MESSAGING_ENGINE_ALLOWLIST`, empty (Mailpit, and no SMS restriction).

**2. Email.** For each of `IDENTITY`, `BILLING` and `APPLICATIONS`, edit these lines in `.env` (v3 sends through Amazon SES in us-east-2, implicit TLS on 465; the SMTP username and password are v3's, from `app/utils/Mailer.php`'s `SendEmailWithoutAttachments`):

```
<SVC>_SMTP_ADDR=email-smtp.us-east-2.amazonaws.com:465
<SVC>_SMTP_TLS=implicit
<SVC>_SMTP_USERNAME=<SES SMTP username>
<SVC>_SMTP_PASSWORD=<SES SMTP password>
<SVC>_EMAIL_FROM=no-reply@vaspro.co
```

The From address must be one SES has verified: `no-reply@vaspro.co` is what v3 sends from. A service refuses to start on a login with `none`, or a username without a password. Mailpit stops receiving mail once these are set.

**3. SMS.** Edit these in `.env`:

```
MESSAGING_ENGINE_AMQP_URL=amqp://<user>:<password>@<engine broker host>:5672/
MESSAGING_ENGINE_ALLOWLIST=2547XXXXXXXX,2547YYYYYYYY
MESSAGING_DLR_SOURCE_CIDRS=<the engine's report addresses>
```

- The broker is v3's `mQueue.rabbitServer` (user `rabbitUser`, password `rabbitPass`, vhost `/`). v4 only checks its exchanges and queues exist (passively) and publishes to `VASPRO_QUICK*` and `VASPRO_OUTBOX_API`.
- **The allowlist** is your own test numbers, E.164 without `+`, comma-separated. **Only Safaricom numbers work for now:** Airtel, Telkom and Equitel are placeholders in `internal/routing/data/ke-networks.json` and are refused `RTE-6001`. A message to any other number fails `RTE-6002` before the engine, and its hold is released; a campaign batch with one is refused whole. Messaging logs `MESSAGING_ENGINE_ALLOWLIST is set` at start.
- **The sender ID** on a live send must be one the engine and Safaricom know under v3's accounts (v3's default is `Vaspro_Info`), active on the dev account.
- **Delivery reports** come back to `https://<API_DOMAIN>/v1/messaging/dlr/kannel_v3/<token>`, only from `MESSAGING_DLR_SOURCE_CIDRS`. The engine's addresses aren't known yet: until they are, messages are sent but stay `sent` (no report), and the gateway logs every request to that route with its caller's `ip` (`docker compose logs gateway | grep dlr`): add the engine's address here, then `make dev-up`.

**4. Apply:** `make dev-up`. Then sign up with a real address (the verification code arrives by email) and send one SMS to an allowlisted number from the dashboard or the API.

**To go back:** empty those lines (and set `*_SMTP_ADDR=mailpit:1025`, `*_SMTP_TLS=none`) and `make dev-up`.

## Billing

Billing (Phase 9) is under `/v1/billing/tenants/{tenantId}/` for clients (a dashboard session) and `/v1/billing/staff/` for staff.

- **Profiles** are made from `tenant.created`, so every account created here gets one (billing day 1, KE's payment terms of 7 days).
- **The daily run** bills due assets and subscriptions at `BILLING_RUN_AT` (21:30 UTC, 00:30 Nairobi). Assets come from applications once a paid code goes live (Phase 10), and from staff (`POST /v1/billing/staff/assets`); USSD is Phase 11.
- **Paying:** auto-pay from the main wallet (a dev top-up funds it), and **Pay now** links, served by payments' checkout through M-Pesa's sandbox (the same Daraja set-up as top-ups, "Payments"). Card payments are off: no card provider is configured here.
- **Emails** (invoices, credit notes, dunning reminders) go to Mailpit, from `BILLING_EMAIL_FROM`.
- **eTIMS is off until you have KRA's sandbox credentials.** Kenya's pack requires eTIMS, so until then **every Kenyan rental, one-off and usage invoice stays "issued, pending eTIMS": it is never emailed, never falls due and is never dunned.** Top-up requests don't need eTIMS and are delivered. To turn it on:
  1. set `BILLING_ETIMS_BASE_URL` to KRA's sandbox URL (`https://etims-api-sbx.kra.go.ke/etims-api`) in `.env`, and run `make dev-up`;
  2. initialise VASPRO's sandbox device (staff only): `$DC run --rm vaspro billing etims-init -by <staff email> -country KE -tin <sandbox PIN> -branch 00 -serial <sandbox device serial>`;
  3. **KE's KRA item codes must be real**: they're null in `packs/ke/pack.yaml` until finance supplies them, and an invoice line without one fails eTIMS (`alert=billing_etims_failed`), visible to staff at `GET /v1/billing/staff/etims-failures`.
  Once KRA accepts an invoice, its PDF (with KRA's number, signature and QR code) is rendered by Gotenberg, stored sealed in the `billing-documents` bucket, and emailed with a Pay now link; it then falls due 7 days on and dunning starts.
- **Its log** warns once a minute that `USSD_EVENTS` doesn't exist (`can't consume a stream yet`): USSD, which publishes billable assets, is Phase 11. Harmless; it stops once it exists.
- **Secrets:** `BILLING_ETIMS_KMS_KEY` (seals KRA's device key) and `BILLING_DOCUMENTS_KMS_KEY` (seals the PDFs), made by `dev-secrets.sh --add-missing`.

## Applications

Applications (Phase 10) is under `/v1/applications/` for clients (a dashboard session or an API client) and `/v1/applications/staff/` for staff (a dashboard session, after `make dev-staff`). The staff console's screens are the frontend team's (`docs/frontend/console-handoff.md`); testers use the API.

- **A sender ID, shortcode or USSD code** is drafted, given its networks and KYB documents (an account's documents, by ID), and submitted; staff move it on from their queue: options for a code, applying, the document checklist (every line verified before approval), approve or reject.
- **KE's values are placeholders** (networks, documents, the 7-day payment window, SLAs) until ops and finance confirm them (`packs/ke/pack.yaml`).
- **Paying:** approval with a setup fee asks billing for a one-off invoice; Kenya's needs eTIMS, so **until eTIMS is on (see "Billing") an approved code waits in `approved_awaiting_payment` and never goes live.** A code with no setup fee is live at once and billing bills its monthly fee.
- **Sandbox applications** move through every state on their own in seconds, with no invoice.
- **Emails** (status changes a client must act on) go to Mailpit, from `APPLICATIONS_EMAIL_FROM`; their links open `APPLICATIONS_DASHBOARD_URL` (`http://localhost:5173` unless set).
- **Operator batches'** CSV columns are a placeholder until ops give each operator's format.

## USSD (Phase 11)

USSD is under `/v1/ussd/tenants/` for clients (a dashboard session or an API client with `ussd:read`/`ussd:manage`). No real USSD gateway calls the dev environment, so **testers use the handset simulator**:

- **Build:** create an app (`menu`, `external` or `callback`), save and publish a menu, claim a sandbox channel on `*999*<ext>#` and point it at the app.
- **Test:** `POST /v1/ussd/tenants/{t}/simulator/sessions` (`code` or `app_id`, `version` draft or published), then `.../input` and `.../cancel`. Sandbox sessions are never charged; a live menu app is previewed (no URL called, nothing recorded). Limits: 200 sessions a day and 60 steps a minute per account (KE's pack).
- **Your own URL** (an external or callback app, a menu's `api_call` or `forward`) must be https and public: the SSRF guard applies. `USSD_ALLOW_INSECURE_URLS=true` in `.env` lets testers use plain http or a private address, for this environment only.
- **Live codes:** KE's live parent codes and fees aren't set (ops and finance), so live channels can't be claimed; live sessions would be charged per session from the USSD token wallet (`GET /v1/ussd/tenants/{t}/status`).
- **Wallet alerts** (`wallet.low_balance`, `wallet.empty`) are emailed to Mailpit by billing, with a top-up link to `BILLING_DASHBOARD_URL` (the API's URL here: the dashboard isn't served).
- **The gateway's route** (`/v1/ussd/gateway/vaspro`) authenticates the gateway with `USSD_GATEWAY_VASPRO_SECRETS`; nothing calls it here.

## The developer portal's APIs (Phase 8)

- **Explorer:** `POST /v1/auth/explorer-tokens` gives an hour-long token for a sandbox client, tied to the session.
- **Webhook inspector:** the delivery log by environment, polled with `changed_since`.
- **Go-live checklist:** `GET /v1/accounts/tenants/{id}/go-live`. **Dev top-ups count as the first top-up here** (`LEDGER_DEV_TOPUPS=true`), so an account can be taken all the way to live credentials.
- **Notices:** `GET /v1/notices` (none yet).
- The frontend's guide is `docs/frontend/portal-handoff.md`.

## Rotating keys and passwords

- **JWT signing key:** `$DC run --rm vaspro identity rotate-signing-key`. The new key signs from then on. The old one stays in `/.well-known/jwks.json` for its 24-hour overlap, so issued tokens keep working. Nothing restarts.
- **Database passwords:** change the value in `.env`, then run `make dev-up`. `db-setup` sets the new password and the services restart with the new URL.
- **`IDENTITY_CHALLENGE_SIGNING_KEY`:** change it and run `make dev-up`. Only in-flight sign-in challenges (5 minutes) are lost.
- **Mailpit's password:** `sudo htpasswd /etc/nginx/.htpasswd-vaspro-mail tester` (without `-c`). Nginx reads the file on each request, so no reload is needed.
- **`ACCOUNTS_KYC_WEBHOOK_SECRET`:** change it and run `make dev-up`. The fake vendor picks it up too.
- **`PAYMENTS_CALLBACK_SECRET` / `PAYMENTS_CHECKOUT_SECRET`:** change it and run `make dev-up`. Pushes in flight lose their callbacks / every checkout link already sent stops working.
- **`CONTACTS_DOWNLOAD_KEY`:** change it and run `make dev-up`. Download links already handed out (5 minutes) stop working.
- **LocalKMS keys** (`IDENTITY_TOTP_KMS_KEY`, `IDENTITY_SIGNING_KEYS_KMS_KEY`, `ACCOUNTS_DOCUMENTS_KMS_KEY`, `PAYMENTS_CREDENTIALS_KMS_KEY`, `WEBHOOKS_SECRETS_KMS_KEY`, `CONTACTS_FILES_KMS_KEY`, `BILLING_ETIMS_KMS_KEY`, `BILLING_DOCUMENTS_KMS_KEY`): data sealed under the old key becomes unreadable (TOTP secrets, signing keys, documents, rail credentials, endpoint secrets, imported files, KRA's device key, invoice PDFs), and there's no re-encryption tool. In this environment, rotating one means `make dev-reset`.
- **TLS certificates:** certbot renews them on its own timer and reloads nginx.

## Known limits

- **Identity sees the gateway's IP** for sign-ins and login alerts (see "Client addresses").
- **Unreachable fake-vendor link.** The KYC "hosted flow" URL points into the private network, and the fake serves no page there. Testers decide checks with `make dev-kyc`.
- **Unused infrastructure.** Grafana isn't in this stack. RabbitMQ is only messaging's stand-in broker (see "Messaging"). ClickHouse is there for webhooks' reports; its events are kept with no limit yet.
- **One country.** Contacts reads imports, STOP replies and preference pages with the one loaded pack (Kenya), an open point in data model §10.
- **No live SMS.** Sandbox messages go through the simulator; live ones are never handed off here (see "Messaging").
- **Kenyan invoices wait for eTIMS** until KRA's sandbox credentials and KE's real item codes exist (see "Billing"). No card payments: no card provider is configured.
- **No Daraja fake here.** Payments talks to Safaricom's real sandbox, so M-Pesa flows need sandbox credentials and Safaricom's callback ranges. Outcomes can't be scripted the way the tests do with `tools/fakes/daraja`.
- **UGX wallets don't settle.** Only Kenya has a pack, so the ledger logs a settlement failure for such wallets each window (see STATUS 3.5).
