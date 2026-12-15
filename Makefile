SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c

COMPOSE := docker compose -f deploy/compose/docker-compose.yml
# The dev environment (docs/runbooks/dev-environment.md).
COMPOSE_DEV := docker compose -f deploy/compose/docker-compose.dev.yml --env-file deploy/compose/.env
GO_PKGS := $(shell go list ./... 2>/dev/null)

.PHONY: up down reset gen gen-check status-size migrate lint test test-int test-contract test-contract-provisional test-perf test-e2e check check-fast load run new-service docs sdks gen-ts postman images staging-env staging-check test-staging dev-up dev-down dev-reset dev-logs dev-kyc dev-staff

up:
	$(COMPOSE) up -d --wait

down:
	$(COMPOSE) down

reset:
	$(COMPOSE) down -v
	$(COMPOSE) up -d --wait

dev-up:
	$(COMPOSE_DEV) up -d --build --wait

dev-down:
	$(COMPOSE_DEV) down

dev-reset:
	$(COMPOSE_DEV) down -v
	$(COMPOSE_DEV) up -d --build --wait

dev-logs:
	$(COMPOSE_DEV) logs -f $(SVC)

# make dev-kyc ID=<check id> STATUS=passed|review|failed|expired (no ID: list)
dev-kyc:
	@if [ -z "$${ID:-}" ]; then $(COMPOSE_DEV) exec kyc-vendor kycvendor list; \
	else $(COMPOSE_DEV) exec kyc-vendor kycvendor decide "$(ID)" "$(STATUS)"; fi

# make dev-staff EMAIL=<user's email> BY=<operator>
dev-staff:
	$(COMPOSE_DEV) run --rm vaspro identity grant-staff -by "$(BY)" "$(EMAIL)"

# Runs every generator whose input already exists. Each step is a no-op,
# not a failure, until the task that introduces its input lands. Every
# generator's output must be named *_gen.<ext> — gen-check's diff is
# scoped to exactly that pattern, so it can tell "generated code is
# stale" apart from "something else in the tree changed" regardless of
# what else is mid-edit (see Makefile history: go.mod, non-generated
# test paths, and plain doc edits all tripped up an earlier, unscoped
# version of this check).
gen:
	@if [ -f sqlc.yaml ]; then sqlc generate; else echo "gen: no sqlc.yaml yet, skipping sqlc"; fi
	@if [ -f buf.yaml ]; then buf lint && buf generate; else echo "gen: no buf.yaml yet, skipping buf"; fi
	@if ls docs/api/*.yaml >/dev/null 2>&1; then \
		for f in docs/api/*.yaml; do \
			case "$$f" in *.oapi-codegen.yaml) continue;; esac; \
			oapi-codegen -config "$$f.oapi-codegen.yaml" "$$f"; \
		done; \
	else echo "gen: no OpenAPI specs yet, skipping oapi-codegen"; fi
	@if [ -f docs/errors/catalogue.yaml ] && [ -d tools/errcodes ]; then go run ./tools/errcodes; \
	else echo "gen: no error catalogue or generator yet, skipping"; fi
	@go run ./tools/apidocs
	@go run ./tools/publicspec

# docs/STATUS.md is loaded into every session, so it stays short.
status-size:
	@n=$$(wc -c < docs/STATUS.md | tr -d ' '); if [ "$$n" -gt 20000 ]; then \
		echo "status-size: docs/STATUS.md is $$n bytes, over the 20,000 limit; move finished detail into docs/status/phase-NN.md"; exit 1; \
	else echo "status-size: docs/STATUS.md is $$n bytes (limit 20,000)"; fi

# protoc plugins can't name their output *_gen, so their *.pb.go files
# are checked too (ADR 0004, amended in task 2.2a), and so is the API
# reference tools/apidocs writes.
gen-check: gen
	@git diff --exit-code -- ':(glob)**/*_gen.*' ':(glob)**/*.pb.go' docs/api/API.md || \
		(echo "gen-check: generated code is out of date; run make gen and commit the result" && exit 1)

# The developer site (task 8.1): the guides, error pages and snippets by
# tools/docsite, then the API reference from the public spec by Redocly
# CLI, pinned and run in Docker. Plain static files in dist/docs.
REDOCLY_IMAGE ?= redocly/cli:1.34.5
docs:
	@rm -rf dist/docs
	@go run ./tools/docsite -out dist/docs
	@docker run --rm -v "$(CURDIR)/dist/docs:/site" $(REDOCLY_IMAGE) build-docs /site/openapi.public.yaml -o /site/reference.html --title "VASPRO API reference"
	@echo "docs: dist/docs/index.html"

# Container images (task 8.7, ADR 0016): one per command, vaspro-<name>,
# and the ops CLI as vaspro-cli. CI tags them with the commit and pushes
# them to GHCR from main.
IMAGE_TAG ?= local
IMAGE_PREFIX ?= vaspro-
IMAGE_CMDS := identity accounts ledger payments webhooks contacts messaging billing applications gateway vaspro-migrate
images:
	@for c in $(IMAGE_CMDS); do \
		name=$$c; [ "$$c" = vaspro-migrate ] && name=migrate; \
		echo "images: $(IMAGE_PREFIX)$$name:$(IMAGE_TAG)"; \
		docker build -q -f deploy/docker/Dockerfile --build-arg PKG=cmd/$$c -t $(IMAGE_PREFIX)$$name:$(IMAGE_TAG) . >/dev/null || exit 1; \
	done
	@echo "images: $(IMAGE_PREFIX)cli:$(IMAGE_TAG)"
	@docker build -q -f deploy/docker/Dockerfile --build-arg PKG=tools/vaspro -t $(IMAGE_PREFIX)cli:$(IMAGE_TAG) . >/dev/null

# The Kubernetes manifests (task 8.7): the staging overlay built and
# validated against Kubernetes 1.31.
KUSTOMIZE_IMAGE ?= registry.k8s.io/kustomize/kustomize:v5.8.3
KUBECONFORM_IMAGE ?= ghcr.io/yannh/kubeconform:v0.8.0
staging-check:
	@docker run --rm --platform linux/amd64 -v "$(CURDIR)/deploy/k8s:/k8s:ro" $(KUSTOMIZE_IMAGE) build /k8s/overlays/staging \
		| docker run --rm -i $(KUBECONFORM_IMAGE) -strict -summary -kubernetes-version 1.31.0 -

# The compose staging profile (task 8.7): fresh keys into dist/, and the
# test that starts it from the images and signs a person up through it.
staging-env:
	@./deploy/compose/staging-env.sh

test-staging:
	go test -tags=staging -count=1 -timeout 30m -v ./test/staging/

# The SDKs, the portal's TypeScript client and the Postman collection
# (task 8.6, OQ-43): built into dist/, never committed; CI uploads them.
OPENAPI_GENERATOR_IMAGE ?= openapitools/openapi-generator-cli:v7.27.0
NODE_IMAGE ?= node:22.23.5-alpine
sdks:
	@OPENAPI_GENERATOR_IMAGE=$(OPENAPI_GENERATOR_IMAGE) ./sdks/generate.sh

gen-ts:
	@rm -rf dist/ts && mkdir -p dist/ts && cp -R clients/ts/. dist/ts/
	@docker run --rm -u "$$(id -u):$$(id -g)" -e HOME=/tmp -v "$(CURDIR):/repo" -w /repo/dist/ts $(NODE_IMAGE) \
		sh -c 'npm install --no-audit --no-fund --silent && npm run --silent generate && npm run --silent build'
	@echo "gen-ts: dist/ts (types in src/schema.d.ts, the client in dist/)"

postman:
	@mkdir -p dist/postman
	@docker run --rm -u "$$(id -u):$$(id -g)" -e HOME=/tmp -v "$(CURDIR):/repo" -w /repo $(NODE_IMAGE) \
		npx --yes openapi-to-postmanv2@6.4.3 -s docs/portal/openapi.public_gen.yaml -o dist/postman/vaspro.postman_collection.json -p -O folderStrategy=Tags
	@echo "postman: dist/postman/vaspro.postman_collection.json"

migrate:
	@for dir in migrations/*/; do \
		schema=$$(basename "$$dir"); \
		[ "$$schema" = clickhouse ] && continue; \
		echo "migrate: $$schema"; \
		goose -dir "$$dir" postgres "$$DATABASE_URL_$$schema" up; \
	done
	@if [ -n "$$CLICKHOUSE_URL" ]; then \
		echo "migrate: clickhouse"; \
		goose -dir migrations/clickhouse clickhouse "$$CLICKHOUSE_URL" up; \
	else echo "migrate: CLICKHOUSE_URL unset, skipping clickhouse"; fi

lint:
	@if [ -z "$(GO_PKGS)" ]; then echo "lint: no Go packages yet, skipping golangci-lint"; \
	else golangci-lint run ./...; fi
	@if command -v gitleaks >/dev/null 2>&1; then gitleaks detect --no-banner --redact --verbose; \
	else echo "lint: gitleaks not installed, skipping secret scan"; fi

test:
	@if [ -z "$(GO_PKGS)" ]; then echo "test: no Go packages yet, skipping"; \
	else go test ./...; fi

# Integration packages each start their own containers (Postgres, NATS,
# Redis, RabbitMQ, SeaweedFS, ...). Go runs one package per CPU by
# default, which on a 10-core machine meant ~300 containers at once on
# an 8 GB Docker VM and containers that never became ready. Capping the
# packages run at once keeps Docker within its means; override with
# `make test-int INTEGRATION_PARALLELISM=n`.
INTEGRATION_PARALLELISM ?= 4

# Go's default of 10 minutes per package is too close: contacts/app took
# 430s locally in task 6.2, and CI's runners are slower.
INTEGRATION_TIMEOUT ?= 25m

test-int:
	@if [ -z "$(GO_PKGS)" ]; then echo "test-int: no Go packages yet, skipping"; \
	else go test -tags=integration -p $(INTEGRATION_PARALLELISM) -timeout $(INTEGRATION_TIMEOUT) ./...; fi

test-contract:
	@if [ -z "$$(go list ./test/contract/... 2>/dev/null)" ]; then echo "test-contract: no packages under test/contract yet, skipping"; \
	else go test -tags=contract ./test/contract/...; fi

# Tests that read a v3 contract sample not yet captured from production
# (test/contract/v3/MANIFEST.md) carry the build tag contract_provisional,
# so `make test` never compiles them (ADR 0014). They run here: first the
# ones without containers, then those that also carry the integration
# tag, which are named TestContract_* so the second run skips the rest of
# the integration suite (test-int's job).
test-contract-provisional:
	go test -tags=contract_provisional ./internal/... ./test/contract/...
	go test -tags=contract_provisional,integration -run '^TestContract_' -p $(INTEGRATION_PARALLELISM) -timeout $(INTEGRATION_TIMEOUT) ./internal/...

# Timing and load checks (build tag perf, with integration for their
# harnesses) run alone, one package at a time, so they measure the code
# rather than the machine's other load; never part of check (decided 24
# Nov; the million-recipient load test joined them 3 Dec). CI runs them
# nightly; run them before a phase's commit.
test-perf:
	go test -tags=integration,perf -run 'Latency|Perf|MillionRecipients' -p 1 -count=1 -timeout $(INTEGRATION_TIMEOUT) ./internal/...

# check-fast is a task's check (CLAUDE.md): everything but the whole
# integration suite, then the integration tests of PKGS, the packages the
# task changed and those importing them, e.g.
#   make check-fast PKGS="./internal/billing/... ./internal/ledger/..."
# Without PKGS it skips integration tests and says so. A phase still needs
# the full check and test-perf.
PKGS ?=
check-fast: status-size gen-check lint test test-contract
	@if [ -z "$(PKGS)" ]; then echo "check-fast: no PKGS given, skipping integration tests"; \
	else go test -tags=integration -p $(INTEGRATION_PARALLELISM) -timeout $(INTEGRATION_TIMEOUT) $(PKGS); fi

test-e2e:
	@if [ -z "$$(go list ./test/e2e/... 2>/dev/null)" ]; then echo "test-e2e: no packages under test/e2e yet, skipping"; \
	else go test -tags=e2e ./test/e2e/...; fi

# test-contract-provisional is in check until every v3 sample it reads is
# captured (ADR 0014); then its tests drop the tag and it leaves.
check: status-size gen-check lint test test-int test-contract test-contract-provisional

load:
	k6 run test/load/$(SCENARIO)

run:
ifdef SVC
	go run ./cmd/$(SVC)
else
	go run ./cmd/vaspro-all
endif

new-service:
	go run ./tools/scaffold -name $(NAME)
