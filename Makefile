SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c

COMPOSE := docker compose -f deploy/compose/docker-compose.yml
GO_PKGS := $(shell go list ./... 2>/dev/null)

.PHONY: up down reset gen gen-check migrate lint test test-int test-contract test-contract-provisional test-perf test-e2e check load run new-service

up:
	$(COMPOSE) up -d --wait

down:
	$(COMPOSE) down

reset:
	$(COMPOSE) down -v
	$(COMPOSE) up -d --wait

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

# protoc plugins can't name their output *_gen, so their *.pb.go files
# are checked too (ADR 0004, amended in task 2.2a).
gen-check: gen
	@git diff --exit-code -- ':(glob)**/*_gen.*' ':(glob)**/*.pb.go' || \
		(echo "gen-check: generated code is out of date; run make gen and commit the result" && exit 1)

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

# Timing checks (build tag perf, with integration for their harnesses)
# run alone, one package at a time, so they measure the code rather than
# the machine's other load; never part of check (decided 24 Nov). CI runs
# them nightly; run them before a milestone.
test-perf:
	go test -tags=integration,perf -run 'Latency|Perf' -p 1 -count=1 -timeout $(INTEGRATION_TIMEOUT) ./internal/...

test-e2e:
	@if [ -z "$$(go list ./test/e2e/... 2>/dev/null)" ]; then echo "test-e2e: no packages under test/e2e yet, skipping"; \
	else go test -tags=e2e ./test/e2e/...; fi

# test-contract-provisional is in check until every v3 sample it reads is
# captured (ADR 0014); then its tests drop the tag and it leaves.
check: gen-check lint test test-int test-contract test-contract-provisional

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
