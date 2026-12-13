# Songbird build entry point. `make check` is the one command that must pass.

SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

GO ?= go

# Dev tools: exact versions, run with `go run`, never installed globally.
STATICCHECK := honnef.co/go/tools/cmd/staticcheck@v0.8.2
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.11.0
GITLEAKS    := github.com/zricethezav/gitleaks/v8@v8.30.1

# Prototype (zero-dependency Node tool). Paths with spaces are fine: the
# variable is only ever used inside double quotes in shell recipes.
PROTOTYPE_DIR ?= prototype

# Go files that belong to this checkout: not agent worktrees under .claude/,
# not anything a package manager unpacked.
GOFILES := find . -name '*.go' -not -path './.claude/*' -not -path '*/node_modules/*' -print0

BIN     := bin/songbird
PKG     := github.com/flightway01/songbird/internal/version
# Only trust git if this directory is the top of its own repository with at
# least one commit, so a fresh copy without .git (or one nested inside some
# other repository) reports version "dev" and commit "unknown".
GIT_OK  := $(shell [ "$$(git rev-parse --show-toplevel 2>/dev/null)" = "$(CURDIR)" ] && git rev-parse -q --verify HEAD >/dev/null 2>&1 && echo yes)
ifeq ($(GIT_OK),yes)
VERSION ?= $(shell git describe --tags --always --dirty)
COMMIT  ?= $(shell git rev-parse --short HEAD)
else
VERSION ?= dev
COMMIT  ?= unknown
endif
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w -X $(PKG).Version=$(VERSION) -X $(PKG).Commit=$(COMMIT) -X $(PKG).Date=$(DATE)

.PHONY: help check fmt fmt-check vet lint test build load vuln secrets prototype-test clean

help: ## List targets
	@grep -E '^[a-z-]+:.*## ' $(firstword $(MAKEFILE_LIST)) | awk -F':.*## ' '{printf "  %-15s %s\n", $$1, $$2}'

check: fmt-check vet lint test build secrets prototype-test ## THE one command: fmt-check vet lint test build secrets prototype-test
	@echo "check: all passed"

fmt: ## Format all Go files in place
	$(GOFILES) | xargs -0 gofmt -w

fmt-check: ## Fail if any Go file is not gofmt-formatted
	@out="$$($(GOFILES) | xargs -0 gofmt -l)"; if [ -n "$$out" ]; then echo "gofmt needed on:"; echo "$$out"; exit 1; fi; echo "fmt-check: ok"

vet: ## go vet
	$(GO) vet ./...

lint: ## staticcheck
	$(GO) run $(STATICCHECK) ./...

test: ## Tests with the race detector and a coverage summary
	$(GO) test -race -count=1 -coverprofile=coverage.out ./...
	@$(GO) tool cover -func=coverage.out | tail -n 1

build: ## Build bin/songbird, stamped with version, commit and date
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/songbird
	@./$(BIN) version

load: ## Gateway under 100/500/1000 streamed requests vs a stand-in backend (not part of check)
	$(GO) test -tags load -count=1 -v -run TestLoad -timeout 20m ./internal/loadtest

vuln: ## govulncheck (needs network; not part of check)
	$(GO) run $(GOVULNCHECK) ./...

secrets: ## gitleaks over the working tree (directory mode; no git needed)
	$(GO) run $(GITLEAKS) dir . --config .gitleaks.toml --redact --no-banner

prototype-test: ## npm test in PROTOTYPE_DIR, if present and node is available
	@if [ -f "$(PROTOTYPE_DIR)/package.json" ] && command -v node >/dev/null 2>&1; then \
		echo "prototype: npm test in $(PROTOTYPE_DIR)"; \
		cd "$(PROTOTYPE_DIR)" && npm test; \
	else \
		echo "prototype: skipped (no $(PROTOTYPE_DIR)/package.json or no node on PATH)"; \
	fi

clean: ## Remove build and coverage output
	rm -rf bin dist coverage.out
