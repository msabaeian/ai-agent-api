SHELL := /bin/bash
APP := agent-server
BIN := bin/$(APP)
PREFIX ?= $(HOME)/.local
CONFIG ?= configs/config.local.yaml
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
GOFILES = $(shell git ls-files '*.go' 2>/dev/null || find . -name '*.go' -not -path './bin/*')

.PHONY: install install-service dev build fake-claude fake-opencode test test-short lint fmt clean help

help: ## Show targets
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  make %-16s %s\n", $$1, $$2}'

build: ## Build bin/agent-server (no host changes)
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o "$(BIN)" ./cmd/server

fake-claude: ## Build the fake Claude CLI used by tests and FAKE_CLAUDE=1 dev mode
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -o bin/fakeclaude ./tests/fixtures/fakeclaude

fake-opencode: ## Build the fake opencode CLI used by tests
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -o bin/fakeopencode ./tests/fixtures/fakeopencode

install: build ## Install the binary to $(PREFIX)/bin (never touches config or secrets)
	./scripts/install.sh "$(BIN)" "$(DESTDIR)$(PREFIX)"

install-service: ## Install systemd (Linux) or launchd (macOS) service files; explicit, needs sudo
	./scripts/install-service.sh

setup-browser: ## Check Chrome/Node, fetch chrome-devtools-mcp, create the opencode Chrome profile (asks before installing)
	./scripts/setup-browser.sh

dev: build ## Run API and worker locally on 127.0.0.1 (FAKE_CLAUDE=1 uses the fake CLI)
	CONFIG="$(CONFIG)" ./scripts/dev.sh

test: ## Run all tests with the race detector
	go test -race -count=1 ./...

test-short: ## Run tests without the race detector
	go test -count=1 ./...

lint: ## go vet, gofmt check, and golangci-lint when installed
	go vet ./...
	@out="$$(gofmt -l $(GOFILES))"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	@if command -v golangci-lint >/dev/null 2>&1; then golangci-lint run ./...; else echo "golangci-lint not installed; skipped (go vet passed)"; fi

fmt: ## Format Go code
	gofmt -w $(GOFILES)

clean: ## Remove build output
	rm -rf ./bin
