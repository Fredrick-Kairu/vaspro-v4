# Staging

The first staging environment (task 8.7, ADR 0016, OQ-44): every service from its image, on Kubernetes, with its own infrastructure in the cluster. Nothing in it is production: no real money moves (Daraja's sandbox only), no real SMS leaves (the engine owners' staging broker only), and no email is sent (Mailpit keeps it).

**Never point staging at v3 production, its database or the production SMS engine.**

## What's where

| Piece | Where |
|---|---|
| Images | `ghcr.io/fredrick-kairu/vaspro-<name>`, one per service, plus `vaspro-migrate` and `vaspro-cli`. CI pushes each from `main`, tagged with the commit and `main`. `make images` builds them locally. |
| Manifests | `deploy/k8s/base` (the services and the migrations Job) and `deploy/k8s/overlays/staging` (the namespace `vaspro-staging`, the images, staging's settings, the infrastructure, the gateway's Ingress). |
| Checks | `make staging-check` builds and validates the manifests (kustomize 5.8.3, kubeconform 0.8.0, Kubernetes 1.31). `test/contract/staging_manifests_test.go` checks every required setting is given. |
| Locally | `make images staging-env`, then the compose staging profile (`deploy/compose/staging.yml`). `make test-staging` starts it and signs a person up through it. |

## Before the first deploy

1. **The host.** The overlay uses the stand-in `api.staging.example.invalid` (and `portal.`, `s3.`). Replace it in `deploy/k8s/overlays/staging/kustomization.yaml` and `ingress.yaml` with staging's real host, and put its certificate in the Secret `vaspro-tls`.
2. **The Secrets.** Generate them once, in your own environment, with `make staging-secrets` (`deploy/k8s/staging-secrets.sh [folder]`; it needs `openssl`). It writes `dist/staging-secrets/`, readable only by you: one `<secret>.env` per Secret below, with fresh random keys and passwords and the database, ClickHouse and object-storage values built to match them, plus `vaspro-object-storage/s3.json`. It never prints a value, and it refuses to overwrite an earlier run. It leaves empty the values that come from their owners, and lists them when it finishes: `PAYMENTS_DARAJA_CALLBACK_CIDRS`, `MESSAGING_ENGINE_AMQP_URL` (messaging can't start without it), `MESSAGING_DLR_SOURCE_CIDRS`, and the certificate in `vaspro-tls`. Fill those in, load the files into the secrets manager, then create the Secrets in `vaspro-staging`:

   ```sh
   for f in dist/staging-secrets/vaspro-*.env; do
     kubectl -n vaspro-staging create secret generic "$(basename "$f" .env)" --from-env-file="$f"
   done
   kubectl -n vaspro-staging create secret generic vaspro-object-storage --from-file=dist/staging-secrets/vaspro-object-storage/s3.json
   kubectl -n vaspro-staging create secret tls vaspro-tls --cert=<the host's certificate> --key=<its key>
   ```

   Then delete `dist/staging-secrets/`: the secrets manager is the copy that's kept. Never commit a value, and never paste one into a ticket or chat. **Run it once per environment, never to "refresh" the values:** see "Changing a key later" below.

   Every key is 32 random bytes, base64, unless it says otherwise. A database URL is `postgres://vaspro_<schema>:<its password>@postgres:5432/<db>?sslmode=disable&search_path=<schema>,public`, with the same password as the migrations' Secret gives that role.

| Secret | Keys |
|---|---|
| `vaspro-identity` | `IDENTITY_DATABASE_URL`, `IDENTITY_TOTP_KMS_KEY`, `IDENTITY_SIGNING_KEYS_KMS_KEY`, `IDENTITY_CHALLENGE_SIGNING_KEY` |
| `vaspro-accounts` | `ACCOUNTS_DATABASE_URL` |
| `vaspro-ledger` | `LEDGER_DATABASE_URL` |
| `vaspro-payments` | `PAYMENTS_DATABASE_URL`, `PAYMENTS_CREDENTIALS_KMS_KEY`, `PAYMENTS_CALLBACK_SECRET`, `PAYMENTS_CHECKOUT_SECRET`, `PAYMENTS_DARAJA_CALLBACK_CIDRS` (Safaricom's published callback ranges, from their documentation at deploy time; empty refuses every callback) |
| `vaspro-webhooks` | `WEBHOOKS_DATABASE_URL`, `WEBHOOKS_CLICKHOUSE_URL` (`clickhouse://<user>:<password>@clickhouse:9000/<db>`), `WEBHOOKS_SECRETS_KMS_KEY`, `WEBHOOKS_SECRET_FINGERPRINT_KEY` |
| `vaspro-contacts` | `CONTACTS_DATABASE_URL`, `CONTACTS_OBJECT_STORAGE_ACCESS_KEY`, `CONTACTS_OBJECT_STORAGE_SECRET_KEY` (an identity in `vaspro-object-storage`'s `s3.json`), `CONTACTS_FILES_KMS_KEY`, `CONTACTS_DOWNLOAD_KEY` |
| `vaspro-messaging` | `MESSAGING_DATABASE_URL`, `MESSAGING_ENGINE_AMQP_URL` (**the engine owners' staging broker**, never production), `MESSAGING_RECIPIENT_HASH_KEY`, `MESSAGING_DLR_TOKEN_KEY`, `MESSAGING_DLR_SOURCE_CIDRS` (the engine's ranges, from its owners; empty refuses every report) |
| `vaspro-billing` | `BILLING_DATABASE_URL`, `BILLING_DOCUMENTS_KMS_KEY` (seals invoices' and credit notes' PDFs: kept as tax records, so never lose it), `BILLING_ETIMS_KMS_KEY` (seals KRA's device key; needed once eTIMS is on), `BILLING_OBJECT_STORAGE_ACCESS_KEY`, `BILLING_OBJECT_STORAGE_SECRET_KEY` (an identity in `vaspro-object-storage`'s `s3.json`, as contacts' is) |
| `vaspro-applications` | `APPLICATIONS_DATABASE_URL` |
| `vaspro-migrate` | `MIGRATE_DATABASE_URL` (the database owner's), `MIGRATE_CLICKHOUSE_URL`, and `MIGRATE_IDENTITY_PASSWORD`, `MIGRATE_ACCOUNTS_PASSWORD`, `MIGRATE_LEDGER_PASSWORD`, `MIGRATE_PAYMENTS_PASSWORD`, `MIGRATE_WEBHOOKS_PASSWORD`, `MIGRATE_CONTACTS_PASSWORD`, `MIGRATE_MESSAGING_PASSWORD`, `MIGRATE_BILLING_PASSWORD`, `MIGRATE_APPLICATIONS_PASSWORD` (each service's login role's; hex or URL-safe, as they go into the database URLs) |
| `vaspro-postgres` | `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB` |
| `vaspro-clickhouse` | `CLICKHOUSE_USER`, `CLICKHOUSE_PASSWORD`, `CLICKHOUSE_DB` |
| `vaspro-object-storage` | `s3.json`: SeaweedFS's S3 identities, as `deploy/compose/seaweedfs-s3.json` but with staging's own key |
| `vaspro-tls` | the host's certificate (`tls.crt`, `tls.key`) |

The gateway needs no Secret.

**Changing a key later** breaks what it sealed or signed: data sealed under a KMS key can't be opened (billing's stored PDFs among them), checkout links and callback and DLR URLs already sent stop working. Rotate deliberately, never by recreating a Secret on a whim.

## Deploying

```sh
kubectl apply -k deploy/k8s/overlays/staging      # namespace, infrastructure, services, the migrations Job
kubectl -n vaspro-staging wait --for=condition=complete job/migrate --timeout=10m
kubectl -n vaspro-staging rollout status deploy --timeout=10m
```

The services wait, not ready, until the migrations have run: each service's `/readyz` checks its database. A release is a new image tag: `cd deploy/k8s/overlays/staging && kustomize edit set image vaspro-<name>=ghcr.io/fredrick-kairu/vaspro-<name>:<commit>` for each, delete the old `migrate` Job, and apply again. The migrations Job runs first; it's safe to run again.

**Rolling back** is the previous tag. Migrations only go forward; a release whose migration can't be undone says so in its PR.

## After the first deploy

As in the dev environment, with `vaspro-cli` (`kubectl -n vaspro-staging run cli --rm -it --image=ghcr.io/fredrick-kairu/vaspro-cli:main --env-from=...`):

1. Grant staff: `vaspro identity grant-staff -by <operator> <email>`, and finance leads.
2. VASPRO's paybill with **Daraja sandbox** credentials: `vaspro payments add-rail-account`, `set-rail-credential` three times (secrets on stdin), `verify-rail-account`, `register-c2b`.
3. **Billing's eTIMS (KRA), when KRA's sandbox credentials exist.** Until then Kenyan rental, one-off and usage invoices wait "pending eTIMS": not emailed, never due, never dunned (top-up requests are delivered). To turn it on:
   - KE's KRA item codes in `packs/ke/pack.yaml` (`billing.item_codes`; finance supplies them, they're null now) in a release;
   - `BILLING_ETIMS_BASE_URL` (KRA's sandbox) in the overlay's `vaspro-billing` settings, with `BILLING_ETIMS_KMS_KEY` already in its Secret;
   - initialise the device: `vaspro billing etims-init -by <staff email> -country KE -tin <VASPRO's KRA PIN> -branch 00 -serial <the device serial KRA issued>`.
4. Billing's documents go to its own bucket (`billing-documents`, made at startup) through the identity above; Gotenberg (in the cluster, reachable only from billing) renders them. Invoice, dunning and applications emails go to Mailpit.
5. Dev top-ups are on in staging (`LEDGER_DEV_TOPUPS=true`), so an account can be taken through the go-live checklist.

## Checking it

- `kubectl -n vaspro-staging get pods`: every pod ready, the `migrate` Job complete.
- Sign up through `https://<host>/v1/auth/signups`; the code is in Mailpit (`kubectl -n vaspro-staging port-forward svc/mailpit 8025`).
- The phase exit gates waiting on staging: a real Daraja sandbox top-up (Phase 4), real SMS through the engine owners' staging engine (Phase 7), KRA's sandbox accepting an invoice and a credit note (Phase 9), a sender ID from draft to active through the console (Phase 10).

## Not here yet

- Secrets from the secrets manager by an operator in the cluster (External Secrets): Phase 17.
- mTLS between services, network policies, autoscaling and more than one replica: Phase 17.
- Managed Postgres, Redis, NATS, ClickHouse and object storage in place of the in-cluster ones.
- Observability (the OTel collector and dashboards): Phase 16.
