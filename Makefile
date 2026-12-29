PREFIX ?= /usr/local
# Release CI pins GoReleaser v2.18.2; without a local install, run that release.
GORELEASER ?= $(or $(shell command -v goreleaser 2>/dev/null),go run github.com/goreleaser/goreleaser/v2@v2.18.2)
# Builds report this version at startup; release builds use the tag.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null)
DESTDIR ?=
SYSCONFDIR ?= /etc
UNITDIR ?= $(SYSCONFDIR)/systemd/system
LOGROTATEDIR ?= $(SYSCONFDIR)/logrotate.d
PORT ?= 8082

.DEFAULT_GOAL := help
.PHONY: help all demo run test test-js test-browser test-imvault test-proxies test-mutations check fmt build clean install install-openrc install-systemd install-logrotate release-check release-snapshot

help: ## Show available commands
	@printf '\nWitmoot\n\n'
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-20s %s\n", $$1, $$2}' $(MAKEFILE_LIST)
	@printf '\nTry it: make demo (or make demo PORT=9000)\n'
	@printf 'Install paths: PREFIX=%s SYSCONFDIR=%s; DESTDIR supports staging.\n\n' "$(PREFIX)" "$(SYSCONFDIR)"

all: check build ## Run checks and build the server

demo: ## Start a disposable board with sample conversations and logins
	go run -buildvcs=false ./scripts/demo -port "$(PORT)"

run: ## Run your board using WITMOOT_* settings (default data: ./data)
	go run -buildvcs=false ./cmd/witmoot

test: ## Run Go tests with the race detector
	go test -race -count=1 ./...

test-js: ## Check the JavaScript syntax (needs Node)
	node --check internal/forum/static/app.js
	node --check internal/forum/static/reading-progress.js

test-browser: build ## Run browser checks (needs Node and Playwright; see README)
	node scripts/browser/check.mjs

test-imvault: build ## Test image integration (set IMVAULT_BINARY; see README)
	node scripts/browser/imvault.mjs

test-proxies: ## Test nginx and Apache TLS proxy examples (needs both servers)
	go test -tags=proxyintegration -count=1 -timeout=60s ./contrib/proxy

MUTATION_TABLES := scripts/mutations/api.json scripts/mutations/audit.json scripts/mutations/community.json scripts/mutations/digest.json scripts/mutations/drafts.json scripts/mutations/integration.json scripts/mutations/join.json scripts/mutations/mentions.json scripts/mutations/recent.json scripts/mutations/setup.json scripts/mutations/views.json scripts/mutations/wish.json

test-mutations: ## Verify community and comfylib integration regressions reject deliberate defects (needs Python 3)
	GOWORK=off python3 scripts/comfy.py mutate $(MUTATION_TABLES)

.PHONY: test-mutation-anchors
test-mutation-anchors: ## Check in about a second that every mutation still finds its code and names one existing test
	GOWORK=off python3 scripts/comfy.py mutate --check $(MUTATION_TABLES) scripts/mutations/sandbox.json scripts/mutations/design.json

# CI spreads the entries over parallel jobs.
MUTATION_SHARD ?= 0/1
.PHONY: test-mutation-shard
test-mutation-shard: ## Run shard MUTATION_SHARD=I/N of the entries test-mutations runs
	GOWORK=off python3 scripts/comfy.py mutate --shard "$(MUTATION_SHARD)" $(MUTATION_TABLES)

# The checks are independent, so check runs them CHECK_JOBS at a time and
# prints each one's output whole when it finishes. CHECK_JOBS=1 runs them in turn.
CHECK_JOBS ?= 4
CHECK_STEPS := test-mutation-anchors check-race test-suite-assets test-config test-design-mutations test-containers test-cli test-js release-check check-vet check-fmt

check: ## Run JavaScript tests, vet, race tests, formatting, and release config checks
	@$(MAKE) --no-print-directory -j$(CHECK_JOBS) --output-sync=target $(CHECK_STEPS)

.PHONY: check-vet check-race check-fmt
check-vet:
	go vet ./...

# RACE_SHARD=I/N runs every Nth race test, starting at test I; CI spreads
# shards 0 to N-1 over parallel jobs.
RACE_SHARD ?= 0/1
.PHONY: test-race
check-race test-race: ## Run every Go test under the race detector
	GOWORK=off python3 scripts/comfy.py race --shard "$(RACE_SHARD)"

check-fmt:
	@test -z "$$(gofmt -l cmd internal contrib scripts)" || { echo 'Run gofmt on Go sources'; exit 1; }

fmt: ## Format Go sources
	gofmt -w cmd internal contrib scripts

build: ## Build the server into bin/witmoot
	mkdir -p bin
	CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/witmoot ./cmd/witmoot

clean: ## Remove generated binaries
	rm -rf bin

release-check: ## Validate the GoReleaser configuration
	GOWORK=off $(GORELEASER) check

release-snapshot: release-check ## Build local archives and Debian packages without publishing
	GOWORK=off $(GORELEASER) release --snapshot --clean --skip=publish

# Service targets install configuration only. Combine with "install" for the binary.
install: build ## Install the binary and documentation
	install -d "$(DESTDIR)$(PREFIX)/bin"
	install -m 0755 bin/witmoot "$(DESTDIR)$(PREFIX)/bin/witmoot"
	install -d "$(DESTDIR)$(PREFIX)/share/doc/witmoot"
	install -m 0644 LICENSE README.md THIRD_PARTY.md "$(DESTDIR)$(PREFIX)/share/doc/witmoot/"

install-openrc: install-logrotate ## Install OpenRC configuration and log rotation
	mkdir -p bin
	@bindir=$$(printf '%s\n' "$(PREFIX)/bin" | sed 's/[\&|]/\\&/g') || exit 1; \
		sed "s|/usr/local/bin|$$bindir|g" contrib/openrc/witmoot > bin/witmoot.openrc
	install -d "$(DESTDIR)$(SYSCONFDIR)/init.d" "$(DESTDIR)$(SYSCONFDIR)/conf.d"
	install -m 0755 bin/witmoot.openrc "$(DESTDIR)$(SYSCONFDIR)/init.d/witmoot"
	@sh scripts/install-config.sh contrib/openrc/witmoot.confd "$(DESTDIR)$(SYSCONFDIR)/conf.d/witmoot" 0600

install-systemd: ## Install systemd configuration
	mkdir -p bin
	@bindir=$$(printf '%s\n' "$(PREFIX)/bin" | sed 's/[\&|]/\\&/g') || exit 1; \
		confdir=$$(printf '%s\n' "$(SYSCONFDIR)" | sed 's/[\&|]/\\&/g') || exit 1; \
		sed -e "s|/usr/local/bin|$$bindir|g" -e "s|/etc/witmoot|$$confdir/witmoot|g" \
			contrib/systemd/witmoot.service > bin/witmoot.service
	install -d "$(DESTDIR)$(UNITDIR)" "$(DESTDIR)$(SYSCONFDIR)/witmoot"
	install -m 0644 bin/witmoot.service "$(DESTDIR)$(UNITDIR)/witmoot.service"
	@sh scripts/install-config.sh contrib/systemd/witmoot.env "$(DESTDIR)$(SYSCONFDIR)/witmoot/witmoot.env" 0600

install-logrotate: ## Install log rotation while preserving local settings
	install -d "$(DESTDIR)$(LOGROTATEDIR)"
	@sh scripts/install-config.sh contrib/logrotate/witmoot "$(DESTDIR)$(LOGROTATEDIR)/witmoot" 0644
	@if [ -z "$(DESTDIR)" ] && ! command -v logrotate >/dev/null 2>&1; then \
		echo 'Warning: install logrotate and enable its cron job or timer to rotate Witmoot logs.' >&2; \
	fi

.PHONY: test-scale
test-scale: ## Build a 300,000 post forum and check query plans and timings (slow; set WITMOOT_SCALE_DB to keep it)
	WITMOOT_SCALE_TEST=1 go test -count=1 -timeout=30m -run '^TestScale' -v ./internal/forum

.PHONY: test-sandbox test-sandbox-mutations
test-sandbox: ## Require real Bubblewrap boundary and lifecycle tests (Linux)
	COMFYWARE_SANDBOX_TEST=1 go test -race -count=1 ./cmd/witmoot -run 'Sandbox|Real'

test-sandbox-mutations: ## Verify sandbox regressions reject deliberate defects (Python 3)
	GOWORK=off python3 scripts/comfy.py mutate scripts/mutations/sandbox.json

.PHONY: test-cli
test-cli: build ## Check hidden password prompts through an actual terminal
	python3 "$$(go list -m -f '{{.Dir}}' github.com/airencracken/comfylib)/tools/check_password_cli.py" --binary bin/witmoot --command create-owner --data-env WITMOOT_DATA_DIR --prompt "Password: " --confirmation "Confirm password: "
	python3 "$$(go list -m -f '{{.Dir}}' github.com/airencracken/comfylib)/tools/check_setup.py" --binary bin/witmoot --app witmoot

.PHONY: test-containers test-container-lifecycle
test-containers: ## Check container release, schema, mutation and publication contracts
	python3 scripts/comfy.py test-containers

test-container-lifecycle: ## Exercise a local image (build it first; needs Docker)
	python3 scripts/comfy.py container-lifecycle --image witmoot:local --version "$(VERSION)" --upgrade

.PHONY: test-container-registry
test-container-registry: ## Exercise real multi-platform publication in an isolated local registry
	python3 scripts/comfy.py container-registry

.PHONY: test-design-mutations
test-design-mutations: ## Verify invitation design regressions reject deliberate defects
	GOWORK=off go mod download
	GOWORK=off python3 scripts/comfy.py mutate scripts/mutations/design.json

.PHONY: test-config
test-config:
	python3 scripts/comfy.py service-config

.PHONY: test-suite-assets
test-suite-assets: ## Verify shared module integration and deployment contracts
	python3 scripts/comfy.py check
	python3 scripts/comfy.py check-docs
	python3 scripts/comfy.py suite-deployment
	python3 scripts/comfy.py release-dispatch

.PHONY: release-preflight test-metrics-browser
release-preflight:
	python3 scripts/comfy.py release-plan --require-clean --cold-cache --output .release/plan.json

test-metrics-browser:
	python3 scripts/comfy.py metrics-browser
