# Quality targets. `make check` is the gate of every task and what CI runs;
# it needs Go and network access only the first time (to install the tools),
# never Docker.

GOLANGCI_LINT_VERSION := v2.15.0
GOVULNCHECK_VERSION   := v1.9.0

# Tools are installed per repo in ./bin so the pinned versions win over
# whatever is on the PATH (e.g. an older golangci-lint v1).
TOOLS_BIN     := $(CURDIR)/bin
GOLANGCI_LINT := $(TOOLS_BIN)/golangci-lint
GOVULNCHECK   := $(TOOLS_BIN)/govulncheck

COVER_PROFILE := coverage.out
FUZZTIME      ?= 30s

# make run reads .env if it exists, otherwise the committed .env.example.
ENV_FILE ?= $(if $(wildcard .env),.env,.env.example)

.DEFAULT_GOAL := help

.PHONY: help tools tidy fmt fmt-check vet lint test cover vuln check fuzz test-integration run up down logs e2e seed explain

help: ## List the available targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z_-]+:.*## / {printf "  %-18s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

tools: $(GOLANGCI_LINT) $(GOVULNCHECK) ## Install the pinned lint and vuln tools in ./bin

$(GOLANGCI_LINT):
	GOBIN=$(TOOLS_BIN) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

$(GOVULNCHECK):
	GOBIN=$(TOOLS_BIN) go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)

tidy: ## Tidy go.mod and go.sum
	go mod tidy

fmt: $(GOLANGCI_LINT) ## Format the code (gofmt -s + goimports)
	$(GOLANGCI_LINT) fmt

fmt-check: ## Fail if any file is not gofmt -s formatted
	@out="$$(gofmt -s -l .)"; \
	if [ -n "$$out" ]; then echo "Files not formatted (run make fmt):"; echo "$$out"; exit 1; fi

vet: ## Run go vet
	go vet ./...

lint: $(GOLANGCI_LINT) ## Run golangci-lint (includes the goimports check)
	$(GOLANGCI_LINT) run ./...

test: ## Run unit tests with the race detector (no Docker)
	go test -race -count=1 ./...

test-integration: ## Run integration tests against a real PostgreSQL (testcontainers; needs Docker)
	go test -race -count=1 -tags integration ./...

cover: ## Run unit tests with coverage and print the per-function summary
	go test -race -count=1 -covermode=atomic -coverprofile=$(COVER_PROFILE) ./...
	go tool cover -func=$(COVER_PROFILE)

fuzz: ## Fuzz the Money parser for FUZZTIME (default 30s)
	go test -run='^$$' -fuzz='^FuzzParseMoney$$' -fuzztime=$(FUZZTIME) ./internal/domain

vuln: $(GOVULNCHECK) ## Scan dependencies and stdlib for known vulnerabilities
	$(GOVULNCHECK) ./...

check: fmt-check vet lint test vuln ## Task gate: fmt-check + vet + lint + test + vuln

run: ## Run the API locally against compose's postgres and wiremock (start them first; loads ENV_FILE)
	go build -o $(TOOLS_BIN)/api ./cmd/api
	set -a && . ./$(ENV_FILE) && set +a && exec $(TOOLS_BIN)/api

up: ## Build and start api + postgres + wiremock, waiting until all are healthy
	docker compose up --build -d --wait

down: ## Stop the compose stack and delete its data volume
	docker compose down -v

logs: ## Follow the compose logs
	docker compose logs -f

# The stack is always torn down (with its volume) when the suite ends, pass
# or fail, so every run starts from an empty database and journal.
e2e: ## Run the e2e tests against a fresh compose stack, then tear it down (needs Docker)
	@trap 'docker compose down -v' EXIT; \
	docker compose up --build -d --wait && \
	go test -race -count=1 -tags e2e ./test/e2e/...

# Performance evidence (T18). Both run psql inside compose's postgres container
# (no local psql needed) against the stack started with `make up`.
PSQL := docker compose exec -T postgres psql -X -q -v ON_ERROR_STOP=1 -U app -d transactions

seed: ## Replace the table's rows with 1M seeded transactions (DEV ONLY: truncates; needs make up)
	$(PSQL) < deploy/perf/seed.sql

explain: ## Run EXPLAIN (ANALYZE, BUFFERS) of the typical GET /transactions queries (run make seed first)
	$(PSQL) < deploy/perf/explain.sql
