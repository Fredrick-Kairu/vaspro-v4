# 0016. Containers, Kubernetes and the first staging environment

**Date:** 2026-12-03 · **Status:** Accepted

Formalises OD-02's default (containers, cloud-agnostic, Kubernetes manifests) for staging, task 8.7. Your answers are OQ-44. Production (Phase 17) builds on it.

## Context
Every service has run only as a binary on a developer's machine or the dev server, from `cmd/<service>`, with its settings exported by hand. Phases 4 and 7 have exit-gate boxes waiting on a staging environment: a real Daraja sandbox top-up, and real SMS through the engine owners' staging engine. Staging needs to run the same artefacts production will, somewhere other than a laptop, without committing to a cloud.

## Decision

### Images
- **One image per command**, from one Dockerfile (`deploy/docker/Dockerfile`, `PKG` naming the command): the eight services, `vaspro-migrate` and the ops CLI (`vaspro-cli`).
- Built static (`CGO_ENABLED=0`) on Go 1.26.11, **on distroless static, nonroot, pinned by digest**: no shell, no package manager, uid 65532. The packs, the API specs and the migrations are in every image under `/app`, the working directory the services' defaults are relative to.
- **CI builds them on every push and scans them with trivy** (a pinned version; a HIGH or CRITICAL finding with a fix fails the job). **From `main` only, CI pushes them to GHCR** (`ghcr.io/<owner>/vaspro-<name>`), tagged with the commit and `main`, with the workflow's own token. Pull requests push nothing.

### Migrations and login roles
- **`vaspro-migrate`** migrates every schema in one database, each schema's goose table its own (`public.goose_<schema>`), and ClickHouse's. Safe to run again.
- It then gives **each service its own login role**, `vaspro_<schema>`, with a password from its Secret: its `<schema>_service` role where the schema has one, or its tables and narrow roles granted directly (identity and accounts, built before that pattern; narrow roles `WITH INHERIT FALSE`). **No service connects as the owner**, so row-level security and the column-limited grants hold exactly as in the tests. The statements are built by the database (`format` with `%I` and `%L`), never by splicing names or passwords.
- On Kubernetes it's a Job run before the services; in compose, a one-shot service the others wait for.

### Kubernetes
- **Kustomize, no templating language.** `deploy/k8s/base` is the services and the migrations Job: one Deployment and Service each, settings in a generated ConfigMap, secrets in a Secret referenced by name, readiness on `/readyz` and liveness on `/healthz`, not root, a read-only root filesystem, no privilege escalation, every capability dropped, no service-account token.
- **`deploy/k8s/overlays/staging`** adds the namespace `vaspro-staging`, the GHCR images, staging's settings (merged into the base's ConfigMaps), an Ingress for the gateway (the only service reachable from outside), and **single-replica Postgres, Redis, NATS, ClickHouse, SeaweedFS, ClamAV and Mailpit in the cluster**, so staging needs nothing else. Managed services replace them later by changing the overlay, not the services.
- **No secret is in the repository**, not even a placeholder. Each Deployment declares the keys its Secret holds (`vaspro.io/secret-keys`); a contract test checks every setting a service requires is in its ConfigMap or that list, and that the runbook names every key. `docs/runbooks/staging.md` says how to create each Secret from the secrets manager.
- External systems come from Secrets and are staging's, never production's: Daraja's sandbox, and the SMS engine owners' staging broker. **Never v3 production.**

### Locally
- **A compose staging profile** (`deploy/compose/staging.yml`, used with the stack's own file) runs every service from its image against the local stack, with keys generated into `dist/` (`make staging-env`), never committed. `make test-staging` starts an isolated copy and signs a person up through the gateway.

## Consequences
- What runs in staging is what CI built and scanned; the dev server can move to the same images.
- A service's new required setting fails the manifests' contract test until the base, the overlay or its Secret's keys give it, and the runbook names it.
- Changing a Secret's key breaks what it sealed or signed (KMS keys, callback, checkout and DLR tokens): rotation is deliberate.
- Single replicas and in-cluster infrastructure suit staging only. Production (Phase 17) needs replicas, managed infrastructure, network policies, mTLS between services and an operator for secrets (External Secrets).
- Prism, kustomize, kubeconform and trivy run as pinned images; no tool needs installing.

## Not decided here
- The cloud and the cluster (OD-02 for production, Phase 17).
- Staging's host name: the overlay carries a stand-in (`example.invalid`) until there is one.
