# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

.DEFAULT_GOAL := help

# `--match='v*'` excludes the `canary--vX.Y.Z` plugin tags created by
# `claude plugin tag` so the binary always stamps itself with the
# nearest binary-release tag (e.g. v0.4.4) and not the lexicographically
# earlier plugin tag at the same commit.
VERSION  ?= $(shell git describe --tags --match='v*' --always --dirty 2>/dev/null || echo dev)
COMMIT   ?= $(shell git rev-parse HEAD 2>/dev/null || echo none)
# Dev builds stamp the HEAD commit date, not wall-clock build time, so an
# unchanged tree rebuilds to a byte-identical binary — that identity is
# what lets install/restart-daemon skip the daemon bounce when nothing
# changed. Releases already stamp the tag's commit date (RELEASE_DATE in
# release-binaries), so this matches the release convention rather than
# diverging from it. Falls back to wall clock outside a git checkout.
DATE     ?= $(shell TZ=UTC git show -s --format=%cd --date=format-local:%Y-%m-%dT%H:%M:%SZ HEAD 2>/dev/null || TZ=UTC date +%Y-%m-%dT%H:%M:%SZ)

# `-s -w` strip the external symbol table and DWARF debug info to cut binary
# size. Go runtime keeps its own function metadata so panic stack traces remain
# readable; what's lost is delve symbolication, `go tool nm`/`objdump`, and
# external profilers that read external symbols. Startup time is unchanged —
# this is a size optimisation, not a speed one.
STRIP_LDFLAGS = -s -w

LDFLAGS = $(STRIP_LDFLAGS) -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)
# Local builds are broker-write capable by default:
# the developer machine always gets the trading binary, so a plain
# `make install` can no longer silently downgrade a trading install.
# Public release artefacts build BOTH variants explicitly in
# scripts/build-release-target.sh; `make build GO_TAGS=""` still produces
# a read-only binary (and says so via the banner below).
GO_TAGS ?= trading
GO_BUILD_TAGS = $(if $(strip $(GO_TAGS)),-tags '$(GO_TAGS)',)

# Every local build, test and gate compiles path-independent: with
# -trimpath the worktrees, each at its own path, share Go build-cache entries instead of each adding its own copy.
# Release builds pass -trimpath themselves (scripts/build-release-target.sh).
export GOFLAGS := $(strip $(filter-out -trimpath,$(GOFLAGS)) -trimpath)

# Install location for `make install`. Defaults to ~/.local/bin (XDG
# user-local convention; usually already on PATH). Override for a system
# install: make install PREFIX=/usr/local (needs sudo). Note: $GOBIN is
# the wrong target here — that's a Go-developer convention for source
# tools, but Canary is an end-user CLI binary and shouldn't require Go to
# be installed at runtime.
PREFIX ?= $(HOME)/.local
RESTART_TIMEOUT ?= 15s

CLAUDE_DIR ?= $(HOME)/.claude
CLAUDE_PLUGIN_ID ?= canary@canary
CLAUDE_PLUGIN_MARKETPLACE ?= $(CURDIR)
# Retired Claude standalone copy; install-skill removes it because the plugin
# ships the same skill and a second copy listed it twice.
LEGACY_CLAUDE_SKILL_DIR := $(CLAUDE_DIR)/skills/canary
CODEX_DIR  ?= $(HOME)/.codex
CODEX_SKILL_DIR ?= $(CODEX_DIR)/skills/canary
SKILL_SRC  ?= claude-plugin/skills/canary

# The newest major releases from main and every older major from
# release/<major>.x (internal/cmd/release-check line). make release also refuses
# a major other than go.mod's, so an older major releases only from its own
# branch's checkout. Callers cannot retarget this pinned variable.
MAIN_BRANCH ?= $(if $(RELEASE_VERSION),$(shell GOFLAGS= go run ./internal/cmd/release-check line '$(RELEASE_VERSION)'),main)
RELEASE_SOURCE_MODE ?= controller
RELEASE_CI_POLL ?= 15s
RELEASE_CI_TIMEOUT ?= 30m
RELEASE_PACKAGING_JOBS ?= 4
RELEASE_CONTROLLER_CONTRACT = release-controller-v1
override release_first_makeflag = $(firstword $(MAKEFLAGS))
override release_compact_makeflags = $(if $(filter --%,$(release_first_makeflag)),,$(if $(findstring =,$(release_first_makeflag)),,$(release_first_makeflag)))
override release_unsafe_makeflags = $(strip $(filter -i --ignore-errors -k --keep-going,$(MAKEFLAGS)) $(if $(findstring i,$(release_compact_makeflags)),i) $(if $(findstring k,$(release_compact_makeflags)),k) $(if $(findstring n,$(release_compact_makeflags)),n) $(if $(findstring t,$(release_compact_makeflags)),t))
# Variables that are constants of the release contract, not caller knobs. A
# command-line or environment assignment beats a makefile one and propagates
# into every sub-make, so each of these can narrow what a release proves while
# every downstream gate still reports success: RELEASE_TARGETS shrinks the
# artifact matrix that assembly then treats as complete. The retired release
# smoke knobs SPX_EXPECTED_REACHABLE and SMOKE_STRICT remain rejected as ambient
# release inputs so a caller cannot appear to weaken the hermetic evidence.
# MAIN_BRANCH retargets the ref
# the candidate lands on and that exact-SHA CI evidence is read for, GO_TAGS
# decides whether the locally built binary can reach the broker write path, and
# STRIP_LDFLAGS is injected verbatim into the published binaries' link flags.
# GO_BUILD_TAGS and LDFLAGS are pinned with them because a derived variable
# that can be overridden directly is a way around the source it derives from,
# and RELEASE_SOURCE_MODE because it selects which commit a publication helper
# proves it is running from. Guarded release targets therefore reject any origin
# but this makefile, the same expansion-time treatment MAKE and MAKEFLAGS
# already get.
override release_pinned_vars = RELEASE_TARGETS SPX_EXPECTED_REACHABLE SMOKE_STRICT MAIN_BRANCH GO_TAGS GO_BUILD_TAGS STRIP_LDFLAGS LDFLAGS RELEASE_SOURCE_MODE
override release_overridden_vars = $(strip $(foreach release_pinned_var,$(release_pinned_vars),$(if $(filter file,$(origin $(release_pinned_var))),,$(release_pinned_var))))
override define release-guard
$(if $(filter default,$(origin MAKE)),,$(error $(1): MAKE must not be overridden))
$(if $(filter file,$(origin MAKEFLAGS)),,$(error $(1): MAKEFLAGS must not be overridden))
$(if $(release_unsafe_makeflags),$(error $(1): unsafe Make flags are forbidden),)
$(if $(filter file,$(origin MAKEFILE_LIST)),,$(error $(1): MAKEFILE_LIST must not be overridden))
$(if $(strip $(MAKEFILES)),$(error $(1): MAKEFILES must be empty),)
$(if $(filter 1,$(words $(MAKEFILE_LIST))),,$(error $(1): exactly one makefile is required))
$(if $(filter Makefile,$(MAKEFILE_LIST)),,$(error $(1): only the canonical Makefile is allowed))
$(if $(release_overridden_vars),$(error $(1): release variables must not be overridden: $(release_overridden_vars)),)
endef
override define require-release-version
@if [ -z "$(RELEASE_VERSION)" ]; then \
	echo "$(1): RELEASE_VERSION is required, e.g. make $(1) RELEASE_VERSION=v4.3.1" >&2; \
	exit 1; \
elif ! echo "$(RELEASE_VERSION)" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$$'; then \
	echo "$(1): RELEASE_VERSION must look like vX.Y.Z (got $(RELEASE_VERSION))" >&2; \
	exit 1; \
fi
endef
MCP_PUBLISHER ?= $(if $(wildcard bin/mcp-publisher),bin/mcp-publisher,mcp-publisher)
RELEASE_WORKTREE_ROOT ?= $(abspath $(CURDIR)/..)
MCP_REGISTRY_AUTO_LOGIN ?= 1
MCP_REGISTRY_LOGIN_METHOD ?= github
STORE_COMPAT_PREVIOUS ?=

.PHONY: help help-all _release-check-bin pipeline-ratchet-check test-sim test-sim-race test-sim-scoped test-sim-scope-check store-compat-check work-compare ci-gate-scope-check repo-layout-check commit-graph-check broker-reach-check daemon-shape-check opend-sim futu-proto-check futu-proto-regen regression-spine-check regression-spine-contract-check regression-spine-rebase build install _install-built restart-daemon uninstall test test-pkg test-support test-internal test-daemon test-daemon-default test-daemon-trading test-integration test-integration-live trading-package-scope-check clean install-plugin install-plugin-refresh install-skill uninstall-skill all check check-fast commit-check go-dependencies-check consumer-listing-check consumer-build-check listing-image-check gofmt-check vet-check staticcheck-check deadcode-check govulncheck-check fmt app-check app-syntax-check app-render-check remote-relay-check npm-mcp-check release-packaging-check app-refresh app-refresh-smoke app-smoke app-smoke-read-only release release-candidate _release-checks _release-candidate-run _release-run _release-publish release-resume _release-resume-run release-binaries release-mcpb release-checksums release-payload-inventory-check release-registry-server registry-login homebrew-tap-update release-auth-preflight release-cadence-check release-origin-check release-ci-wait _release-ci-wait-historical release-main-candidate-check release-controller-source-check release-source-mode-check release-tag-candidate-check release-plugin-tag-candidate-check release-github-candidate-check release-github-assets registry-publish registry-publish-verify-first release-site-check stamp smoke smoke-build smoke-only smoke-fast version plugin-check plugin-listing-check parity-check modernize modernize-check docs-regen docs-check refresh-spx-members refresh-fund-sectors hook-version-check registry-version-check changelog-check changelog-lint changelog-lint-historical docs-html-check tracked-media-check pages-build pages-coverage earnings-list earnings-list-carry earnings-list-replace earnings-backtest account-data-check hook-behavior-check agent-config-check

RELEASE_CHECK_BIN := $(shell git rev-parse --absolute-git-dir 2>/dev/null || echo .git)/tools-bin/release-check

_release-check-bin:
	@mkdir -p "$(dir $(RELEASE_CHECK_BIN))"
	@GOFLAGS= go build -o "$(RELEASE_CHECK_BIN)" ./internal/cmd/release-check

HELP_PRIMARY := build install restart-daemon uninstall clean fmt version \
	check-fast check test test-sim store-compat-check smoke smoke-fast \
	docs-regen docs-check docs-html-check app-check app-render-check app-refresh \
	stamp release-candidate release release-resume help-all

help: ## List common targets (use help-all for every internal target)
	@awk -v allow=" $(HELP_PRIMARY) " 'BEGIN {FS = ":.*##"; print "Common targets (default: help; run `make help-all` for every target):\n"} \
		/^[a-zA-Z][a-zA-Z0-9_-]+:.*##/ { if (index(allow, " " $$1 " ") > 0) printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2 }' \
		$(MAKEFILE_LIST)
	@echo
	@echo "Common flow:  make fmt && make test && make build   (test already runs check)"
	@echo "Daemon flow:  make restart-daemon   (builds, installs, and activates; FORCE=1 adds canary restart --force)"
	@echo "Release flow: make release-candidate RELEASE_VERSION=vX.Y.Z   (checks, pushes HEAD, waits for green CI), then make release RELEASE_VERSION=vX.Y.Z"
	@echo "              tags + pushes + cross-compiles + creates GitHub Release with binaries attached"

help-all: ## List every target, including internal gate legs and release plumbing
	@awk 'BEGIN {FS = ":.*##"; print "All targets:\n"} \
		/^[a-zA-Z][a-zA-Z0-9_-]+:.*##/ { printf "  \033[36m%-30s\033[0m %s\n", $$1, $$2 }' \
		$(MAKEFILE_LIST)

regression-spine-check: ## Reintroduce selected historical bugs and prove the compact current tests kill them
	@$(LEG) regression-spine ./scripts/test-regression-spine.sh

regression-spine-contract-check: ## Verify the historical-regression manifest still names present focused tests and its mutations apply or follow moved code (changes no file)
	@bash -n scripts/test-regression-spine.sh
	@./scripts/test-regression-spine.sh --contract-only

regression-spine-rebase: ## Write mutations and test packages that moved to their new places, each once its test caught the defect there (reads the index)
	@$(LEG) regression-spine-rebase ./scripts/test-regression-spine.sh --rewrite

build: ## Compile the canonical bin/canary executable
	@mkdir -p bin
	@rm -f bin/ibkr
	go build $(GO_BUILD_TAGS) -ldflags '$(LDFLAGS)' -o bin/canary ./cmd/canary
	@case " $(GO_TAGS) " in (*" trading "*) ;; (*) \
		echo "NOTE: built WITHOUT broker-write capability (read-only daemon)."; \
		echo "      Installing this over a trading build silently downgrades it."; \
		echo "      For order placement build with: make install GO_TAGS=trading"; \
	;; esac

install: build _install-built ## Install only the canonical canary executable to $(PREFIX)/bin

_install-built:
	@install -d "$(PREFIX)/bin"
	@for path in "$(PREFIX)/bin/canary" "$(PREFIX)/bin/ibkr"; do \
		if [ -e "$$path" ] || [ -L "$$path" ]; then \
			if [ ! -f "$$path" ] || [ -L "$$path" ]; then \
				echo "install: refusing executable path $$path because it is not a regular file" >&2; \
				exit 1; \
			fi; \
		fi; \
	done
	@if cmp -s bin/canary "$(PREFIX)/bin/canary"; then \
		echo "canary unchanged at $(PREFIX)/bin/canary — skipping copy"; \
	else \
		stage="$(PREFIX)/bin/.canary-install.$$$$"; \
		trap 'rm -f "$$stage"' EXIT HUP INT TERM; \
		install -m 0755 bin/canary "$$stage" && \
		mv -f "$$stage" "$(PREFIX)/bin/canary" && \
		echo "Installed canary to $(PREFIX)/bin"; \
	fi
	@rm -f "$(PREFIX)/bin/ibkr" "$(PREFIX)/bin/canary.bak" "$(PREFIX)/bin/ibkr.bak"
	@# Write missing templates and report the migration the daemon applies to
	@# existing files at its next start; installation never converts them, so a
	@# running older daemon never reads keys it does not know. Never fatal.
	@"$(PREFIX)/bin/canary" policy ensure || echo "install: policy file check failed; the daemon retries at start" >&2
	@echo "Restart the daemon and any running app with: $(PREFIX)/bin/canary restart"

# Skip the bounce when the freshly-built binary is byte-identical to the
# installed one AND the canonical daemon is already running — restarting
# then buys nothing, disturbs other sessions' in-flight CLI calls, and
# re-rolls the TWS client-slot retention race on the pinned client ID.
# Byte-identity is meaningful because DATE stamps the commit date (above),
# so unchanged source ⇒ unchanged binary. A daemon that is not running does
# not satisfy the skip: the target installs the binary and starts it.
# FORCE=1 always installs and restarts.
restart-daemon: build ## Install + restart daemon, skipped when the binary is unchanged (FORCE=1 always bounces)
	@if [ -z "$(FORCE)" ] && cmp -s bin/canary "$(PREFIX)/bin/canary" && \
		pgrep -f "$(PREFIX)/bin/canary daemon" >/dev/null 2>&1; then \
		echo "binary unchanged and daemon running — skipping restart (FORCE=1 to bounce anyway)"; \
	else \
		$(MAKE) --no-print-directory _install-built && \
		"$(PREFIX)/bin/canary" restart --timeout $(RESTART_TIMEOUT) $(if $(FORCE),--force,); \
	fi

APP_SMOKE_URL ?= http://127.0.0.1:8765
APP_SMOKE_BROWSER ?= chromium
APP_SMOKE_EXPECT_COMMIT ?= $(COMMIT)
APP_SMOKE_REQUIRE_READY ?= false
app-check: app-syntax-check ## Fast app gate: production logging + SPA syntax and Node tests
	@command -v node >/dev/null 2>&1 || { echo "app-check: node not found — this gate is binding, install Node.js" >&2; exit 1; }
	go test -run TestProductionAppLoggingIsLeveled ./internal/app
	node --test internal/app/web/test/*.test.mjs scripts/lib-app-*_test.mjs

# Go embedding accepts arbitrary bytes: a syntax error in app.js or
# service-worker.js still compiles, passes the substring-based contract
# tests, and ships a dead PWA. This is the one
# non-Go binding dependency in `make check` — deliberate: a gate that
# self-skips when node is missing is not a gate. GitHub-hosted runners
# ship node, and local browser smokes already require it.
app-syntax-check: _release-check-bin ## Embedded PWA assets parse: all internal/app/web/*.js (node --check) + manifest JSON
	@"$(RELEASE_CHECK_BIN)" app-syntax

# The hosted transport relay is a production component (architecture.md)
# whose test suite was previously invoked by no gate — repo-wide green
# said nothing about it. The tests import only node: builtins plus the
# local worker module, so bare `node --test` mirrors the package's
# `npm test` without adding npm to the binding dependency surface.
remote-relay-check: ## Cloudflare remote-relay unit tests (node --test, no npm needed)
	@command -v node >/dev/null 2>&1 || { echo "remote-relay-check: node not found — this gate is binding, install Node.js" >&2; exit 1; }
	cd packaging/cloudflare/remote-relay && node --test test/*.test.js

npm-mcp-check: _release-check-bin ## npx @osauer/canary-mcp launcher unit tests and version lockstep (node --test, no npm needed)
	@command -v node >/dev/null 2>&1 || { echo "npm-mcp-check: node not found — this gate is binding, install Node.js" >&2; exit 1; }
	@"$(RELEASE_CHECK_BIN)" npm-version
	cd packaging/npm/canary-mcp && node --test test/*.test.js

release-packaging-check: _release-check-bin ## Verify tag-isolated assembly, archive contents, release-pinned links, and release-gate fixtures
	@"$(RELEASE_CHECK_BIN)" packaging-suite "$(RELEASE_PACKAGING_JOBS)"
	@go test -run TestCanaryMCPLauncherScript ./internal/cmd/release-check
	@./scripts/publish-npm-mcp_test.sh

app-refresh: install ## Install, restart the shared app host, and print a local pairing URL
	"$(PREFIX)/bin/canary" restart --app --timeout $(RESTART_TIMEOUT)
	@for i in $$(seq 1 60); do \
		if curl -fsS $(APP_SMOKE_URL)/manifest.webmanifest >/dev/null 2>&1; then break; fi; \
		sleep 0.5; \
	done
	"$(PREFIX)/bin/canary" app pair --public-url $(APP_SMOKE_URL) --json

app-refresh-smoke: app-refresh ## Refresh the shared app host, then run the browser app smoke
	$(MAKE) app-smoke APP_SMOKE_URL=$(APP_SMOKE_URL) APP_SMOKE_BROWSER=$(APP_SMOKE_BROWSER)

app-smoke: ## Pair and browser-smoke a running Canary app without manually scanning its QR code
	node scripts/app-browser-smoke.mjs --base-url $(APP_SMOKE_URL) --browser $(APP_SMOKE_BROWSER) --no-notification

app-smoke-read-only: ## GET-only app/browser/status/static/listener/provenance smoke; never pairs or mutates app state
	node scripts/app-browser-smoke.mjs \
		--base-url $(APP_SMOKE_URL) \
		--browser $(APP_SMOKE_BROWSER) \
		--read-only=true \
		--asset-root "$(CURDIR)/internal/app/web" \
		--canary-bin "$(PREFIX)/bin/canary" \
		--expected-commit $(APP_SMOKE_EXPECT_COMMIT) \
		--require-ready=$(APP_SMOKE_REQUIRE_READY)

app-render-check: ## Hermetic production-app render with synthetic pairing/reload/auth recovery; never reads desk account data
	PLAYWRIGHT_NODE_MODULES="$(CURDIR)/internal/app/web/node_modules" $(LEG) app-render node scripts/app-browser-smoke.mjs \
		--browser $(APP_SMOKE_BROWSER) \
		--round4-synthetic=true

uninstall: ## Remove Canary and any pre-upgrade executable residue from $(PREFIX)/bin
	rm -f "$(PREFIX)/bin/canary" "$(PREFIX)/bin/ibkr" "$(PREFIX)/bin/canary.bak" "$(PREFIX)/bin/ibkr.bak"
	@echo "Removed Canary executables and pre-upgrade residue from $(PREFIX)/bin"

TEST_JOBS ?= 8
TEST_MAKEFLAGS = $(if $(filter 0,$(MAKELEVEL)),-j$(TEST_JOBS),)
# Every gate leg runs under the timer, which prints its elapsed and CPU time
# and passes its exit status through unchanged.
LEG = ./scripts/timed-leg.sh

# One gate at a time on this machine, from any worktree: check, check-fast,
# test, test-sim and the release's local steps take scripts/with-gate-lock.sh,
# and a second gate waits for the first (two gates side by side failed timed
# scenarios at load 31 on 14 cores). A gate holds the lock from its first leg
# to its last, simulator tier included, so none starts between two of its
# steps. The release lets go while it waits for hosted CI.

# The daemon legs come first: they are the longest, and make starts
# prerequisites in order as job slots free. The timing summary prints on
# failure too, so a slow or failing leg is named either way.
#
# regression-spine-check is not part of this gate, which runs only steps
# that verify the candidate. It mutates
# committed HEAD, so before a commit it re-proves the previous commit's
# tests, never the tree under test. It stays binding where HEAD is the
# candidate: CI's test-internal job on every pushed SHA, which the release
# waits for, and by hand before deleting a safety test (AGENTS.md).
test: ## Full gate: check + render + pkg, support, and daemon/integration tests (-race), overlapped
	@start=$$(date +%s); timing=$$(mktemp "$${TMPDIR:-/tmp}/canary-gate-timing.XXXXXX") || exit 1; \
	GATE_TIMING_FILE="$$timing" ./scripts/with-gate-lock.sh test sh -c '$(MAKE) $(TEST_MAKEFLAGS) test-daemon check app-render-check test-pkg test-support store-compat-check \
		CHECK_DEPS="$(filter-out $(CHECK_TEST_LEGS),$(CHECK_DEPS))" CHECK_SIM=0 && \
		$(MAKE) test-sim-scoped'; \
	status=$$?; $(LEG) --summary "$$timing" "$$start"; rm -f "$$timing"; exit $$status
	$(call gate-stamp,test)

# The store-compatibility gate: the candidate daemon must start on the store
# the previous build wrote, and the previous build on the store the candidate
# wrote, so an install can always be rolled back. Three daemons run through
# canary-sim (the TWS simulator, its own socket and state directory, no
# gateway, no public site); the candidate runs until it has published a
# regime snapshot of its own, about five minutes. A build once refused every
# start on the live store with a projection content mismatch that no unit
# test exercised, and its fix could not be rolled back.
# It runs in `make test` (the tier before an install) and in the release
# body before the tag; `make check` leaves it out, it builds the previous
# release and takes about five minutes. The previous build is the nearest
# v* tag; before installing over a build that is not a release, name the
# running build's commit: make store-compat-check
# STORE_COMPAT_PREVIOUS=<commit>. The release body sets it empty: its
# baseline is the previous release.
store-compat-check: ## Candidate starts on the previous build's store and the previous build on the candidate's (canary-sim, hermetic; STORE_COMPAT_PREVIOUS=<rev>, default the previous release)
	$(LEG) store-compat go run ./internal/cmd/store-compat $(if $(STORE_COMPAT_PREVIOUS),-previous $(STORE_COMPAT_PREVIOUS))

# Only a save above internal/cmd/store-compat/quiet-limits.txt fails and, on macOS,
# a disk-write count above disk-budget.txt beside it; the rest is a report.
work-compare: ## Compare what the previous release and the candidate save over one scripted day; fails when the candidate saves more than its limits while nothing happens or, on macOS, writes more to disk than its budget (canary-sim, hermetic; WORK_COMPARE_PREVIOUS=<rev>, default the previous release)
	$(LEG) work-compare go run ./internal/cmd/store-compat -work $(if $(WORK_COMPARE_PREVIOUS),-previous $(WORK_COMPARE_PREVIOUS))

# A gate that passes ends with one line naming the tree it proved, for the
# completion report to quote verbatim: `gate check at <HEAD>[-dirty] exit 0`.
# A failing gate never reaches it; make's `***` lines are the failure record.
define gate-stamp
@printf 'gate %s at %s exit 0\n' '$(1)' "$$(git describe --always --dirty 2>/dev/null || echo unknown)"
endef

# Compatibility spelling retained for older contributor and agent workflows.
# The repository has one canonical gate.
commit-check: check ## Compatibility alias for the canonical repository gate

# Binding pre-commit gate: agent config/hooks + formatting + go vet +
# staticcheck + govulncheck + plugin manifest validation. Fails on stdlib
# vulnerabilities too — keep Go patched.
# staticcheck and govulncheck are pinned in tools/go.mod, outside the shipped
# product graph. `go -C tools tool -n` resolves the pinned binary; invoking
# that path here keeps analysis rooted at the product module.
#
# CHECK_DEPS gates the optional pieces of the check matrix. Default is the
# full strict gate (plugin-check + parity-check + every Go test leg CI runs).
# CI without the `claude` CLI on PATH overrides with
# CHECK_DEPS=parity-check — the MCP↔CLI drift gate (parity-check) is what we
# cannot skip; plugin-manifest validation is recoverable because the schema
# is small and changes go through PR review anyway, and CI runs each test
# leg as its own job.
#
# CHECK_TEST_LEGS are CI's Go test jobs, so a tree that passes check cannot
# turn CI red on a test.
# ci-gate-scope-check now fails when ci.yml runs a make target that is neither
# here nor in CI_ONLY_TARGETS. `make test` drops these legs from its check
# leg, since it runs the same suites itself.
CHECK_TEST_LEGS = test-daemon-trading test-daemon-default test-internal test-pkg test-support
# CI-only, with the reason check skips each: app-render-check needs
# Playwright's Chromium (`make test` runs it); regression-spine-check mutates
# committed HEAD, so before a commit it would prove the previous commit (see
# the note above `test`); futu-proto-regen needs protoc, which only a
# developer machine and its own CI job carry (futu-proto-check needs none and
# is in check); listing-image-check needs a container runtime, which CI's
# runners carry (listing-binary_test.sh in check proves the binary without
# one); consumer-build-check builds a git archive of HEAD, so before a commit
# it would prove the previous commit.
CI_ONLY_TARGETS = app-render-check regression-spine-check futu-proto-regen listing-image-check consumer-build-check
CHECK_DEPS ?= plugin-check parity-check $(CHECK_TEST_LEGS)
CHECK_JOBS ?= $(shell n=$$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4); [ "$$n" -lt 8 ] && echo "$$n" || echo 8)
CHECK_TARGETS = $(CHECK_DEPS) ci-gate-scope-check pipeline-ratchet-check repo-layout-check commit-graph-check hook-version-check registry-version-check agent-config-check regression-spine-contract-check go-dependencies-check broker-reach-check daemon-shape-check deadcode-check futu-proto-check modernize-check docs-check docs-html-check changelog-check account-data-check release-packaging-check app-check remote-relay-check npm-mcp-check gofmt-check vet-check staticcheck-check $(if $(filter 1,$(SKIP_VULNCHECK)),,govulncheck-check)
CHECK_TARGETS += plugin-listing-check test-sim-scope-check gate-lock-check consumer-listing-check
CHECK_MAKEFLAGS = $(if $(filter 0,$(MAKELEVEL)),-j$(CHECK_JOBS),)
check: _release-check-bin ## agent config/hooks + Go docs/format/vet/staticcheck/vulns + modernize/plugin/parity/docs/changelog/account/app checks + CI's Go test legs, then the simulator tier when the order path changed (binding pre-commit gate)
	@# The simulator tier comes after the parallel legs, not among them: its
	@# 32 daemons would share the cores with the race legs and the scenarios'
	@# waits are timed. `make test` runs check beside its own legs, so it sets
	@# CHECK_SIM=0 and runs the tier itself once they are done.
	./scripts/with-gate-lock.sh check sh -c '$(LEG) check $(MAKE) $(CHECK_MAKEFLAGS) $(CHECK_TARGETS)$(if $(filter 0,$(CHECK_SIM)),, && $(MAKE) test-sim-scoped)'
	$(call gate-stamp,check)

# Everything `check` runs but its Go test legs, from the same list, so a new
# check joins both. It takes no gate lock: it may run while another gate does,
# in any worktree. It yields the processor to that gate, whose scenarios are
# timed and run under a nice of their own, and it builds the site beside dist/pages, because docs-html-check
# empties the directory it builds in. Every other check writes only to
# temporary directories, Go's caches and the worktree's staticcheck cache,
# listens only on free loopback ports and starts no browser.
check-static: _release-check-bin ## Every check of `make check` but its Go test legs, without the gate lock; goes on after a failure (run it before any gate)
	@./scripts/gate-disk-check.sh
	nice -n 19 $(LEG) check-static $(MAKE) -k $(CHECK_MAKEFLAGS) PAGES_DIST_DIR=dist/pages-static $(filter-out $(CHECK_TEST_LEGS),$(CHECK_TARGETS))
	$(call gate-stamp,check-static)

check-fast: _release-check-bin ## Fast inner-loop Go gate: gofmt + vet (incl. canaryvet) + daemon-shape + repo-layout + staticcheck + cached non-daemon tests (use make check before commit)
	./scripts/with-gate-lock.sh check-fast $(LEG) check-fast $(MAKE) $(CHECK_MAKEFLAGS) gofmt-check vet-check pipeline-ratchet-check daemon-shape-check repo-layout-check commit-graph-check staticcheck-check test-internal test-pkg test-support

# The vendored OpenD definitions and the Go generated from them. The check binds
# files to pkg/futu/internal/pb/MANIFEST without protoc; only the regeneration
# (a developer action, and its own CI job) proves the code came from them.
futu-proto-check: ## Bind the vendored OpenD definitions and generated code to their manifest (needs no protoc)
	@./scripts/futu-proto.sh check

futu-proto-regen: ## Regenerate pkg/futu/internal/pb with the protoc the manifest names and rewrite the manifest
	@./scripts/futu-proto.sh regen

ci-gate-scope-check: _release-check-bin ## Every make target the ci workflow runs is a check leg or a named CI-only target
	@"$(RELEASE_CHECK_BIN)" ci-gate-scope .github/workflows/ci.yml "$(CHECK_TEST_LEGS)" "$(CI_ONLY_TARGETS) docs-html-check account-data-check changelog-check commit-graph-check pipeline-ratchet-check"

pipeline-ratchet-check: _release-check-bin ## Reject CI/Makefile weakening (continue-on-error, || true), regression-spine drops, and test-surface bloat
	@"$(RELEASE_CHECK_BIN)" pipeline-ratchet

repo-layout-check: _release-check-bin ## Enforce root inventory, site/docs/packaging boundaries, README safety and the daemon root file ceiling; print sizes
	@"$(RELEASE_CHECK_BIN)" repo-layout

commit-graph-check: _release-check-bin ## Enforce linear commit topology, area-prefixed commit subjects, and unique subjects from baseline onward
	@"$(RELEASE_CHECK_BIN)" commit-graph

go-dependencies-check: _release-check-bin ## Enforce the minimal product module and tidy isolated build-tool modules
	@"$(RELEASE_CHECK_BIN)" go-deps $(if $(CANARY_HYPERSERVE_WITNESS_DIR),--hyperserve-witness-dir "$(CANARY_HYPERSERVE_WITNESS_DIR)",)

# Read routes that reach the IBKR connector outside the broker seam, found by
# a call graph over both product builds (tools/brokerreach). The list in
# internal/daemon/testdata/direct-ibkr-reads.txt only shrinks.
broker-reach-check: ## Hold the routes that read IBKR outside the broker seam to a list that only shrinks
	@set -e; \
		bin="$$(git rev-parse --absolute-git-dir)/tools-bin/brokerreach"; \
		mkdir -p "$$(dirname "$$bin")"; \
		GOWORK=off go -C tools test ./brokerreach >/dev/null; \
		GOWORK=off go -C tools build -o "$$bin" ./brokerreach; \
		"$$bin" -C "$(CURDIR)"

# The shape rules of internal-docs/guides/daemon-shape.md, measured in both
# builds. internal/daemon/testdata/shape-debt.txt holds what is still open.
daemon-shape-check: ## Hold internal/daemon and its parts to the shape rules, with a list of open cases that only shrinks
	@set -e; \
		bin="$$(git rev-parse --absolute-git-dir)/tools-bin/daemonshape"; \
		mkdir -p "$$(dirname "$$bin")"; \
		GOWORK=off go -C tools test ./daemonshape ./movecheck >/dev/null; \
		GOWORK=off go -C tools build -o "$$bin" ./daemonshape; \
		"$$bin" -C "$(CURDIR)"

consumer-listing-check: ## Prove the default binary answers MCP initialize and tools/list over stdio
	@./scripts/listing-binary_test.sh

consumer-build-check: _release-check-bin ## Target module: a consumer of the public packages builds from a git archive of HEAD
	@"$(RELEASE_CHECK_BIN)" consumer-build

listing-image-check: ## The MCP listing image: build the root Dockerfile from HEAD and probe it offline (needs a container runtime; CI runs it)
	@./scripts/listing-image.sh

gofmt-check: _release-check-bin ## Verify tracked / non-gitignored Go files are gofmt'd
	@"$(RELEASE_CHECK_BIN)" gofmt-check

# The Go analysers below take their package list from go-tracked-packages.sh:
# what `go list` matches, minus gitignored directories such as tmp/ probes,
# which `./...` would otherwise include (same scope as gofmt-check).
vet-check: ## Run go vet and Canary's architectural vettool (both default and trading-tag builds)
	@set -e; \
		vetbin="$$(git rev-parse --absolute-git-dir)/tools-bin/canaryvet"; \
		mkdir -p "$$(dirname "$$vetbin")"; \
		GOWORK=off go -C tools test ./canaryvet >/dev/null; \
		GOWORK=off go -C tools build -o "$$vetbin" ./canaryvet; \
		pkgs_default=$$(./scripts/go-tracked-packages.sh ./...); \
		pkgs_trading=$$(./scripts/go-tracked-packages.sh -tags trading ./...); \
		go vet $$pkgs_default & pid1=$$!; \
		go vet -tags trading $$pkgs_trading & pid2=$$!; \
		go vet -vettool="$$vetbin" $$pkgs_default & pid3=$$!; \
		go vet -tags trading -vettool="$$vetbin" $$pkgs_trading & pid4=$$!; \
		st=0; wait $$pid1 || st=1; wait $$pid2 || st=1; wait $$pid3 || st=1; wait $$pid4 || st=1; exit $$st

deadcode-check: _release-check-bin ## Fail on functions outside test files that no shipped command reaches
	@"$(RELEASE_CHECK_BIN)" deadcode

# Merge build results so helpers used only by trading are not falsely marked
# unused in the read-only build. Analysis and merge failures both remain fatal.
# Staticcheck stores source paths even with trimpath, and results from another
# worktree break the variant merge. The cache therefore lives in this
# worktree's own Git directory: repeat runs reuse it, no other worktree reads
# it, and `git worktree remove` deletes it. Each build has its own: running
# side by side they would overwrite each other's entries and reuse nothing.
staticcheck-check: ## Run and merge staticcheck for default and trading builds
	@set -e; \
		dir=$$(mktemp -d "$${TMPDIR:-/tmp}/canary-staticcheck.XXXXXX"); \
		trap 'rm -rf "$$dir"' EXIT HUP INT TERM; \
		cache="$$(git rev-parse --absolute-git-dir)/staticcheck-cache"; \
		tool=$$(go -C tools tool -n staticcheck); \
		pkgs_default=$$(./scripts/go-tracked-packages.sh ./...); \
		pkgs_trading=$$(./scripts/go-tracked-packages.sh -tags trading ./...); \
		STATICCHECK_CACHE="$$cache/default" "$$tool" -f binary $$pkgs_default > "$$dir/default" & pid1=$$!; \
		STATICCHECK_CACHE="$$cache/trading" "$$tool" -f binary -tags trading $$pkgs_trading > "$$dir/trading" & pid2=$$!; \
		st=0; wait $$pid1 || st=1; wait $$pid2 || st=1; \
		[ "$$st" -eq 0 ] || exit $$st; \
		"$$tool" -merge "$$dir/default" "$$dir/trading"

# Reachability depends on source and build tags, not only dependencies. Always
# scan both product builds; a dependency-only daily stamp can hide new calls
# into vulnerable code. Go and the scanner retain their own download caches.
govulncheck-check: ## Scan both product builds, developer tools and docs generator
	@set -e; \
		tool=$$(go -C tools tool -n govulncheck); \
		pkgs_default=$$(./scripts/go-tracked-packages.sh ./...); \
		pkgs_trading=$$(./scripts/go-tracked-packages.sh -tags trading ./...); \
		"$$tool" $$pkgs_default & pid1=$$!; \
		"$$tool" -tags trading $$pkgs_trading & pid2=$$!; \
		"$$tool" -C tools -tags=tools -scan=module & pid3=$$!; \
		(cd tools/docs-html && "$$tool" ./...) & pid4=$$!; \
		st=0; wait $$pid1 || st=1; wait $$pid2 || st=1; wait $$pid3 || st=1; wait $$pid4 || st=1; exit $$st

# Validate the Claude Code plugin + marketplace manifests with the official
# `claude plugin validate` tool. The TestSkill* gates in internal/cli (run
# via parity-check) catch the prose-drift class `claude plugin validate`
# doesn't see (it checks the JSON, not SKILL.md).
plugin-check: ## Validate plugin/marketplace manifests with `claude plugin validate --strict`
	@command -v claude >/dev/null 2>&1 || { echo "claude CLI not on PATH; install Claude Code or skip with: make check CHECK_DEPS='parity-check $(CHECK_TEST_LEGS)'"; exit 1; }
	claude plugin validate --strict .
	claude plugin validate --strict claude-plugin
	@out=$$(claude plugin tag claude-plugin --dry-run --force 2>&1) || { \
		printf '%s\n' "$$out" >&2; \
		echo "plugin-check: the release tags the plugin with this command after the version tag is public; it must find the manifest" >&2; \
		exit 1; \
	}

# claude-plugin/ is what Anthropic's directory lists and the only copy of the
# plugin's files: its hooks, skill, launcher and plugin.json are edited there.
# plugin-listing-check proves the folder against the directory's checklist.

plugin-listing-check: _release-check-bin ## Prove claude-plugin/ meets the Claude directory's listing rules and matches its sources
	@"$(RELEASE_CHECK_BIN)" plugin-listing

# Root server.json is the MCP Registry template: release-registry-server
# reads its name/description and stamps version/packages from
# RELEASE_VERSION into dist/server.json. Pin it to plugin.json and enforce
# the MCP Registry's 100-character description cap in `make check` so drift
# fails before commit.
registry-version-check: _release-check-bin ## Ensure server.json tracks plugin.json and stays registry-publishable
	@"$(RELEASE_CHECK_BIN)" registry-version

# The pre-tool-use hook is a broker guardrail with real routing logic
# (read-only allowlists, write gates, composition checks). Table-driven
# behavior cases keep both failure directions gated: false-allow (agent
# reaches a write) and false-block (read paths break).
hook-behavior-check: ## Run table-driven allow/block cases against the broker hooks
	@set -e; \
		bin="$$(git rev-parse --absolute-git-dir)/tools-bin/canary-hook-engine"; \
		mkdir -p "$$(dirname "$$bin")"; \
		go build -o "$$bin" ./cmd/canary; \
		CANARY_HOOK_BIN="$$bin" bash scripts/canary-pre-tool-use_test.sh & pid1=$$!; \
		CANARY_HOOK_BIN="$$bin" HOOK_UNDER_TEST=.codex/hooks/canary-pre-tool-use.sh bash scripts/canary-pre-tool-use_test.sh & pid2=$$!; \
		st=0; wait $$pid1 || st=1; wait $$pid2 || st=1; exit $$st

agent-config-check: hook-behavior-check ## Validate project agent config, hooks, and read-only reviewer roles
	@bash -n claude-plugin/hooks/canary-pre-tool-use.sh .codex/hooks/canary-pre-tool-use.sh
	@go test ./internal/agentconfig/

# Drift gate for the session-start hook's fallback plugin version (major.minor
# lockstep with claude-plugin/.claude-plugin/plugin.json). Fails closed if the
# assignment line is missing or duplicated.
hook-version-check: _release-check-bin ## Ensure session-start.sh fallback version tracks claude-plugin/.claude-plugin/plugin.json (major.minor)
	@"$(RELEASE_CHECK_BIN)" hook-version

# Drift gate for the reduced MCP surface: the retained tests pin CLI/tool
# mapping, read-only discovery, schemas, and inventory headroom.
parity-check: ## Verify MCP tool inventory matches the CLI surface
	go test -run 'TestParity|TestNoTradingTools|TestDeskDiscoveryToolsStayReadOnly|TestMCPToolsDeclareCataloguedMethodsAndHeadroom' ./internal/mcp/

# Idiom-drift gate. `go fix -diff` is the toolchain-native fixer (tracks the
# Go version pinned in go.mod); `go tool modernize` runs the broader x/tools
# analyzer suite (range N, wg.Go, b.Loop, maps.Copy, SplitSeq, new(expr), …).
# Version of modernize is pinned via the `tool` directive in tools/go.mod, so
# this gate is reproducible without adding analyzer dependencies to the
# product module or installing an ambient `@latest` binary.
#
# Stream discipline + chatter filter:
#   - `go fix -diff` writes the unified diff to stdout, download chatter to
#     stderr → capture stdout (no redirect needed; stderr stays visible).
#   - `go tool modernize` writes diagnostics AND `go: downloading …` lines to
#     stderr (the latter when go.mod's tool deps aren't cached — every fresh
#     CI run hits this). Same stream means we can't separate by redirection;
#     instead we capture stderr, check the exit status, then filter chatter.
# A future kindness: `go: downloading` is the only chatter we've observed, so
# if the tool ever grows another routine stderr message, extend the filter
# explicitly instead of weakening it.
#
# The modernize analyser does not skip generated files. The protobuf code under
# pkg/futu/internal/pb is bound to its manifest byte for byte and a rewrite
# would break the regeneration's zero diff, so that analyser leaves it out.
modernize-check: _release-check-bin ## go fix -diff + modernize gate (Go idiom drift vs go.mod's go version)
	@"$(RELEASE_CHECK_BIN)" modernize-check

modernize: ## Apply go fix + modernize rewrites in place
	pkgs=$$(./scripts/go-tracked-packages.sh ./...) && go fix $$pkgs
	@pkgs=$$(./scripts/go-tracked-packages.sh ./...) && \
		pkgs=$$(printf '%s\n' "$$pkgs" | grep -v '^\./pkg/futu/internal/pb/' || true) && \
		tool=$$(go -C tools tool -n modernize) && "$$tool" -fix $$pkgs

# Regenerate the docs/reference/*.md pages from their generators. The
# generators live under internal/cmd/docgen/; each emits one markdown file
# from the canonical source (Go struct tags + `// docgen:env` comments
# for config-ref; the internal/mcp.Tools registry for mcp-tools; the
# internal/cli command registry for cli-ref; the canonical Flex query manifest
# for edge-flex; the daemon's coverage table for broker-coverage). Run this
# after editing internal/daemon/coverage.go or a route's capability, or after
# editing
# internal/config/config.go, internal/mcp/tools.go, internal/cli/cli.go,
# internal/cli/catalog.go, or adding/changing a // docgen:env comment, and
# commit the diff alongside the source change. `make docs-check` enforces
# no drift.
docs-regen: ## Regenerate checked-in documentation sources
	go run ./internal/cmd/docgen/config-ref
	go run ./internal/cmd/docgen/config-ref -policy-help
	go run ./internal/cmd/docgen/mcp-tools
	go run ./internal/cmd/docgen/cli-ref
	go run ./internal/cmd/docgen/edge-flex
	go run ./internal/cmd/docgen/broker-coverage
	go run ./internal/cmd/docgen/mcp-tools -card-write
	go run ./internal/cmd/docgen/agent-policy

# docs-check is the CI gate: regenerate to a tempfile, diff against the
# checked-in copy, fail if they differ. Catches the "I changed a struct
# tag but forgot to regen" case. Wired into `make check` so it cannot
# be skipped. Uses POSIX tempfiles (not bash process substitution) so
# the recipe runs under /bin/sh on every host.
docs-check: _release-check-bin ## Verify checked-in docs/reference/*.md match what the generators emit
	@go test ./internal/cmd/docgen/config-ref ./internal/cmd/docgen/cli-ref ./internal/cmd/docgen/edge-flex ./internal/cmd/docgen/broker-coverage
	@go run ./internal/cmd/docgen/mcp-tools -card-check
	@go run ./internal/cmd/docgen/agent-policy -check
	@"$(RELEASE_CHECK_BIN)" docs-sync

# Markdown is the only prose authority for the generator-declared pages. The
# Pages artifact is built from tracked sources; generated HTML never returns to
# the Git tree. Structural and link checks inspect the exact artifact deployed.
PAGES_DIST_DIR ?= dist/pages
docs-html-check: ## Build and verify the complete Pages artifact
	@go -C tools/docs-html test ./...
	@$(MAKE) pages-build PAGES_DIST_DIR="$(PAGES_DIST_DIR)"

tracked-media-check: _release-check-bin ## Refuse tracked audio/video binaries in Git (host films externally under media.osauer.dev)
	@"$(RELEASE_CHECK_BIN)" repo-layout

pages-build: ## Build the deployable Pages artifact from tracked sources
	@rm -rf "$(PAGES_DIST_DIR)"
	@mkdir -p "$(PAGES_DIST_DIR)/docs"
	@cp -R site/. "$(PAGES_DIST_DIR)/"
	@cp -R docs/. "$(PAGES_DIST_DIR)/docs/"
	@find "$(PAGES_DIST_DIR)/docs" -name "*.md" -exec perl -pi -e 's{\.\./\.\./site/diagrams/}{../../diagrams/}g' {} +
	@mkdir -p "$(PAGES_DIST_DIR)/.well-known/mcp"
	@cp site/mcp-server.json "$(PAGES_DIST_DIR)/.well-known/mcp/server.json"
	@go -C tools/docs-html run . -root ../.. -output-root "$(abspath $(PAGES_DIST_DIR))" -check-links

# The published statement-coverage reports for pkg/ibkr and pkg/futu, the
# surface listing sites read instead of a README claim. Runs after
# pages-build, in the deploy workflow only: the tests already run in the
# check legs, and the report is not an input to any link check. pkg/futu is
# measured on the client package alone, as test-pkg's floor measures it.
# The synthetic OpenD for witnesses of the OpenD path. Not a release binary and not
# a gate: it prints its address and serves until stopped.
opend-sim: ## Run the synthetic OpenD on a free loopback port and print its address
	@go run ./internal/cmd/opend-sim -clock now

pages-coverage: ## Write pkg/ibkr's and pkg/futu's coverage reports and badge JSON into dist/pages/coverage
	@GOFLAGS= go run ./internal/cmd/release-check pages-coverage dist/pages/coverage

# The earnings releases list the daemon's earnings windows are computed from
# (internal/earningsdates). Runs after pages-build, in
# the deploy workflow only, so a pull request never contacts SEC. A push
# carries the published list forward; a scheduled run refreshes it from
# SEC's nightly archive.
earnings-list: ## Refresh the earnings releases list from SEC's nightly archive into dist/pages/data
	@go run ./internal/cmd/earnings-list build -refresh -out dist/pages/data/earnings-releases.v1.json

earnings-list-carry: ## Copy the published earnings releases list into dist/pages/data without contacting SEC
	@go run ./internal/cmd/earnings-list build -out dist/pages/data/earnings-releases.v1.json

earnings-list-replace: ## Refresh the earnings releases list and publish it even when it lost history (manual repair)
	@go run ./internal/cmd/earnings-list build -refresh -replace -out dist/pages/data/earnings-releases.v1.json

earnings-backtest: ## Measure the earnings windows against the bar on SEC's archive (downloads 1.6 GB)
	@go run ./internal/cmd/earnings-list backtest

# Pull the current S&P-500 membership list from Wikipedia and rewrite
# internal/breadth/spx/members_data.go. Invoked by `make release` so a
# freshly-tagged binary always carries a current list; a release that
# would change the file fails-closed with a "commit and re-run" message
# so the tag and binary stay coherent (see the refresh-spx-members
# block inside `release:` for the dirty-tree guard).
refresh-spx-members: ## Refresh internal/breadth/spx/members_data.go from Wikipedia
	go run ./internal/cmd/refresh-spx-members

# SPY's GICS sector split for the portfolio look-through (#45). Not part of
# `make release`; QQQ and IWM stay hand-maintained in holdings/sector_classification.go.
refresh-fund-sectors: ## Refresh internal/daemon/holdings/fund_sectors_data.go (SPY sector weights) from State Street
	go run ./internal/cmd/refresh-fund-sectors

fmt: ## Apply gofmt -w to every tracked / non-gitignored .go file
	@# Same scope as `make check` so `make fmt && make check` is idempotent,
	@# skipping tracked paths deleted in the working tree.
	@git ls-files --cached --others --exclude-standard '*.go' | \
		while IFS= read -r f; do [ -e "$$f" ] && printf '%s\n' "$$f"; done | \
		xargs gofmt -w

# Library tests. The pkg/ibkr suite is fully hermetic — a captured wire
# fixture (testdata/wire) plus net.Pipe-driven handshake tests; no live
# gateway is required. The end-to-end
# gateway path is covered by test/integration. Timeout sized for CI's
# slower runners — local runs typically finish in <30s.
#
# -race is on: this layer carries the wire-path goroutines (rate-limiter
# dispatch, msg-204 notice recovery, slot accounting) and was the last
# package family without race coverage.
#
# Hermetic suites run WITHOUT -count=1 so Go's content-addressed test
# cache applies: unchanged packages report cached passes in ~0s and only
# edited packages re-run. The cache only ever serves passes for identical
# inputs, so nothing green is taken on faith — a flake reruns on any
# input change. test/integration keeps -count=1 below because gateway
# state is invisible to the cache key.
#
# pkg/futu (the OpenD client) runs under -race beside pkg/ibkr and then
# again for its coverage floor: 80 percent of the client package alone
# (-coverpkg=./pkg/futu; the simulator and the generated protobuf code do
# not count), measured with the awk the Pages badge uses, so a commit below
# the bar fails this leg on every machine and in CI. The trading-tagged
# build of pkg/futu arrives with its order writes, on its own line outside
# TRADING_PKG_TESTS so trading-package-scope-check stays exact.
test-pkg: _release-check-bin trading-package-scope-check ## Run pkg/ibkr/... (default + trading-sensitive only) and pkg/futu/... tests under -race, then hold pkg/futu to its 80% coverage floor
	@set -eu; \
		trading_re=$$("$(RELEASE_CHECK_BIN)" trading-run-regex pkg/ibkr); \
		$(LEG) pkg go test -race -timeout=180s ./pkg/ibkr/... & pid1=$$!; \
		$(LEG) pkg-trading go test -race -timeout=180s -tags trading -run "$$trading_re" $(TRADING_PKG_TESTS) & pid2=$$!; \
		$(LEG) pkg-futu go test -race -timeout=180s ./pkg/futu/... & pid3=$$!; \
		"$(RELEASE_CHECK_BIN)" futu-coverage 80 & pid4=$$!; \
		st=0; wait $$pid1 || st=1; wait $$pid2 || st=1; wait $$pid3 || st=1; wait $$pid4 || st=1; exit $$st

# Command entrypoints, the public Go client (the root package and its fake
# daemon in canarytest) and the hermetic registry metadata helper are shipped
# surfaces too. Keep them in one explicit race-enabled leg so both local
# `make test` and CI exercise them without depending on package discovery
# elsewhere in the matrix.
test-support: ## Run command and Go client support tests under -race
	$(LEG) support-cmd go test -race -timeout=180s ./cmd/...
	$(LEG) support-client go test -race -timeout=60s ./pkg/canary ./pkg/canarytest/...

# The TWS simulator's scenarios: the real daemon against pkg/ibkr/twssim
# (internal-docs/guides/tws-simulator.md). The daemon's trading leg runs
# only their smoke. The whole tier (about two minutes) runs in `make check`
# when the change touches a package the daemon links (test-sim-scoped,
# scripts/test-sim-scope.sh) and in the release body before every tag.
# On main the change is what the last release lacks. Hosted CI sets CHECK_SIM=0.
test-sim: ## Run every TWS simulator scenario (real daemon against pkg/ibkr/twssim; about two minutes)
	@# One process once took 3492.8 s; scripts/test-sim.sh runs
	@# TEST_SIM_JOBS copies side by side, each scenario in one of them.
	./scripts/with-gate-lock.sh test-sim $(LEG) sim ./scripts/test-sim.sh

# The same scenarios with the race detector on: the only run of the whole
# daemon, end to end, under it. No gate runs it; RUN narrows it to the
# scenarios a change touches (RUN='^TestSimulatedTWSExitPlan').
test-sim-race: ## Run the TWS simulator scenarios under the race detector (several minutes; RUN=<regex> for some)
	TEST_SIM_RACE=1 ./scripts/with-gate-lock.sh test-sim-race $(LEG) sim-race ./scripts/test-sim.sh $(if $(RUN),'$(RUN)')

test-sim-scoped: ## Run the simulator tier when the change since local main touches the order path; say so either way
	@if paths=$$(./scripts/test-sim-scope.sh changed); then \
		echo "test-sim-scoped: the order path changed; running make test-sim:"; \
		printf '  %s\n' $$paths; \
		$(MAKE) test-sim; \
	else \
		echo "test-sim-scoped: no order-path file changed since local main; the simulator tier did not run"; \
	fi

gate-lock-check: ## Two gates never overlap, check and check-fast hold the lock for all their steps, check-static takes none and runs all of check but its test legs, none starts on a nearly full disk, and a process a leg leaves running holds up no gate
	@./scripts/with-gate-lock_test.sh
	@./scripts/timed-leg_test.sh

test-sim-scope-check: ## Every file that sends the broker an order, cancel, staging or WhatIf is in the simulator tier's scope
	@./scripts/test-sim-scope.sh check

test-integration: ## Run hermetic CLI/daemon lifecycle integration tests; never probes a live Gateway
	INTEGRATION_TEST_MODE=hermetic $(LEG) integration go test -race -count=1 -timeout=420s -run '^TestLifecycle_' ./test/integration/...

test-integration-live: ## Require and exercise a live Gateway; absence or failed handshake is an error
	./scripts/with-gateway-lock.sh env INTEGRATION_TEST_MODE=live go test -v -race -count=1 -timeout=420s -skip '^TestLifecycle_' ./test/integration/...

# Daemon + CLI integration tests. -race is on for the daemon path because
# this layer carries the goroutines (subscriptions, idle timer, signal
# handlers); race detector earns its slot here. Binding targets separate
# hermetic lifecycle coverage from strict live-Gateway evidence.
#
# The integration leg is serialized across sessions via with-gateway-lock:
# its client IDs and daemon spawns hit the shared TWS gateway, and two
# overlapping runs used to flake with error 326 and force a full re-run.
#
# Packages whose source or test files differ under the trading build tag run
# their tests in both modes. Importing a tagged package from a trading test
# does not run that package's own tests, so each one is listed here, in the
# leg that runs it. The scope check compares every tracked package's file
# lists across the two modes with these lists and fails on any difference,
# so a newly tagged file cannot fall outside the matrix.
TRADING_PKG_TESTS = ./pkg/ibkr
TRADING_INTERNAL_TESTS = ./internal/cli ./internal/mcp
TRADING_DAEMON_TESTS = ./internal/daemon
trading-package-scope-check: _release-check-bin
	@"$(RELEASE_CHECK_BIN)" trading-scope "$(TRADING_PKG_TESTS)" "$(TRADING_INTERNAL_TESTS)" "$(TRADING_DAEMON_TESTS)"

test-internal: _release-check-bin trading-package-scope-check ## Run internal/... excluding daemon root (targeted -race on concurrent pkgs, non-race on canaryvet-verified pure pkgs, minimal -tags trading)
	@set -eu; \
		pure_pkgs=$$("$(RELEASE_CHECK_BIN)" internal-test-split --pure); \
		race_pkgs=$$("$(RELEASE_CHECK_BIN)" internal-test-split --race); \
		cli_re=$$("$(RELEASE_CHECK_BIN)" trading-run-regex internal/cli); \
		mcp_re=$$("$(RELEASE_CHECK_BIN)" trading-run-regex internal/mcp); \
		$(LEG) internal-pure go test -timeout=600s $$pure_pkgs & pid1=$$!; \
		$(LEG) internal-race go test -race -timeout=600s $$race_pkgs & pid2=$$!; \
		$(LEG) internal-trading-cli go test -race -timeout=600s -tags trading -run "$$cli_re" ./internal/cli & pid3=$$!; \
		$(LEG) internal-trading-mcp go test -race -timeout=600s -tags trading -run "$$mcp_re" ./internal/mcp & pid4=$$!; \
		st=0; wait $$pid1 || st=1; wait $$pid2 || st=1; wait $$pid3 || st=1; wait $$pid4 || st=1; exit $$st

# The daemon root's two build modes are separate CI jobs:
# together they were the ubuntu test job's 7.5-minute tail, and they share
# nothing but the scope check, so they parallelize cleanly.
#
# Each mode runs sharded: one -race binary, its tests dealt to
# DAEMON_DEFAULT_SHARDS / DAEMON_TRADING_SHARDS processes with private HOME/XDG
# directories, accepted only when every listed test reported once. Within one
# process the ~1,240 non-parallel tests ran one after another and were the
# whole wall-clock cost.
DAEMON_DEFAULT_SHARDS ?= 8
DAEMON_TRADING_SHARDS ?= 4
test-daemon-default: trading-package-scope-check ## Daemon root default build (sharded) + hermetic lifecycle integration
	@set -eu; \
		$(LEG) daemon-default ./scripts/sharded-go-test.sh -shards $(DAEMON_DEFAULT_SHARDS) -timeout 600s ./internal/daemon & pid1=$$!; \
		$(MAKE) test-integration & pid2=$$!; \
		st=0; wait $$pid1 || st=1; wait $$pid2 || st=1; exit $$st

test-daemon-trading: _release-check-bin trading-package-scope-check ## Daemon root trading build (write path + trading-sensitive tests, sharded)
	@set -eu; \
		skip="$$(mktemp "$${TMPDIR:-/tmp}/canary-trading-skip.XXXXXX")"; \
		trap 'rm -f "$$skip"' EXIT HUP INT TERM; \
		"$(RELEASE_CHECK_BIN)" trading-skip-list internal/daemon >"$$skip"; \
		$(LEG) daemon-trading ./scripts/sharded-go-test.sh -tags trading -skip-file "$$skip" -shards $(DAEMON_TRADING_SHARDS) -timeout 600s $(TRADING_DAEMON_TESTS)

# The three legs are make prerequisites of one sub-make, not three recipe
# lines, so they share the caller's job slots and run side by side. One
# after another they would put both daemon modes (about 17 minutes together)
# on the critical path of `make test`.
test-daemon: trading-package-scope-check ## Run internal/... and hermetic integration under -race in both build modes
	$(MAKE) $(TEST_MAKEFLAGS) test-daemon-trading test-daemon-default test-internal

# Install the standalone skill bundle under the Codex skill root. Claude Code
# gets the same SKILL.md from the plugin, so no Claude copy is installed.
# Dogfood path only — end users get the skill via `/plugin install canary`.
# Idempotent: re-running updates files in place.
install-skill: build ## Install SKILL.md to the global Codex skill dir and refresh the Claude plugin (dogfood path)
	install -d $(CODEX_SKILL_DIR)
	install -m 0644 $(SKILL_SRC)/SKILL.md $(CODEX_SKILL_DIR)/SKILL.md
	@echo "Installed skill to $(CODEX_SKILL_DIR)"
	@if [ -d "$(LEGACY_CLAUDE_SKILL_DIR)" ]; then \
		rm -rf "$(LEGACY_CLAUDE_SKILL_DIR)"; \
		echo "Removed retired Claude skill copy $(LEGACY_CLAUDE_SKILL_DIR)"; \
	fi
	@echo
	@echo "Prefer the plugin install path for end users:"
	@echo "  /plugin marketplace add osauer/canary"
	@echo "  /plugin install canary"
	@echo
	@echo "For a global Bash(canary ...) allowlist, copy examples/canary.settings.json"
	@echo "into your ~/.claude/settings.json by hand (the SKILL frontmatter already"
	@echo "grants the read patterns when the skill is active)."
	@if command -v claude >/dev/null 2>&1; then \
		echo; \
		echo "Refreshing the Claude Code plugin from this checkout so the skill, MCP tools and hooks update..."; \
		$(MAKE) --no-print-directory install-plugin-refresh; \
	else \
		echo; \
		echo "Claude CLI not on PATH; skipped Claude Code plugin refresh."; \
	fi

install-plugin: build install-plugin-refresh ## Install/update the Claude Code plugin from this checkout (dogfood path)

install-plugin-refresh:
	@command -v claude >/dev/null 2>&1 || { echo "claude CLI not on PATH; install Claude Code first" >&2; exit 1; }
	claude plugin validate .
	claude plugin marketplace add "$(CLAUDE_PLUGIN_MARKETPLACE)"
	@if claude plugin list --json 2>/dev/null | grep -q '"id": "$(CLAUDE_PLUGIN_ID)"'; then \
		claude plugin uninstall "$(CLAUDE_PLUGIN_ID)"; \
	fi
	claude plugin install "$(CLAUDE_PLUGIN_ID)"
	@echo "Installed Claude Code plugin $(CLAUDE_PLUGIN_ID) from $(CLAUDE_PLUGIN_MARKETPLACE)"
	@echo "Restart Claude Code or run /reload-plugins to load plugin MCP servers."

uninstall-skill: ## Remove the dogfood skill install from the global Codex skill dir
	rm -rf $(CODEX_SKILL_DIR)
	rm -rf $(LEGACY_CLAUDE_SKILL_DIR)

clean: ## Remove bin/ and dist/
	rm -rf bin dist

# Cross-compile release tarballs for the OS/arch matrix this project actually
# supports. The daemon uses Unix-only primitives (Setsid, flock, AF_UNIX
# sockets); Windows is intentionally out of scope and would require a port.
# Each tarball contains the stamped binary plus LICENSE + README.md so a
# colleague can extract, drop into ~/.local/bin, and run.
RELEASE_TARGETS = darwin-arm64 darwin-amd64 linux-amd64 linux-arm64
DIST_DIR = dist
RELEASE_BUILD_JOBS ?= 4

release-site-check: ## Require osauer.dev/canary static site sync for non-patch releases
	$(call require-release-version,$@)
	GOFLAGS= go run ./internal/cmd/release-check site-sync $(RELEASE_VERSION)

# VERSION defaults to `git describe`, so only a typed one counts.
stamp: ## Set every mechanical version stamp for a release: make stamp VERSION=vX.Y.Z
	$(if $(filter command line,$(origin VERSION)),,$(error stamp: VERSION is required, e.g. make stamp VERSION=v5.0.1))
	@GOFLAGS= go run ./internal/cmd/release-check stamp "$(VERSION)"

smoke-build: ## Compile the bin/wire-assert helper used by `make smoke`
	@mkdir -p bin
	go build -o bin/wire-assert ./internal/cmd/wire-assert

# Run wire-smoke against the *existing* bin/canary without rebuilding it.
# The release flow uses this so it can exercise the version-stamped
# binary produced by `make build VERSION=$(RELEASE_VERSION)`, instead
# of clobbering that stamp with a `git describe` rebuild via the smoke
# dep chain.
#
# Drives bin/canary against a reachable TWS/Gateway session with the wire interceptor
# enabled and asserts per-command protocol-level invariants — catches
# bugs the unit suite can't see (e.g. the v0.24.x productionLegFetcher
# bug where the gateway sent the right ticks but the daemon read the
# wrong field).
#
# SMOKE_STRICT controls the no-gateway posture (forwarded to the script
# as CANARY_SMOKE_STRICT):
#   SMOKE_STRICT=0 (default) → SKIP cleanly when no gateway is up; lets
#                              user-invoked `make smoke` work on a laptop
#                              without paper-account IBKR access.
#   SMOKE_STRICT=1 → FAIL when no gateway is up; use for an explicitly required
#                    wire-path witness so absence cannot masquerade as proof.
#                    Paper TWS/Gateway is accepted because the smoke is read-only.
SMOKE_STRICT ?= 0

# SPX_EXPECTED_REACHABLE — default ON in this repo because this is the
# dev machine with CBOE OPRA entitlement; the user's standing guardrail
# is: "no SPX data would be
# a bug on my setup." If the exact SPX daemon probe returns an
# entitlement-skipped result, fail loudly rather than silently passing
# the smoke. Override with `make smoke SPX_EXPECTED_REACHABLE=0` on
# accounts that legitimately lack SPX entitlement.
SPX_EXPECTED_REACHABLE ?= 1

smoke-only: smoke-build ## Run wire smoke against existing bin/canary (no rebuild); SMOKE_STRICT=1 makes no-gateway a failure
	@if [ ! -x bin/canary ]; then \
		echo "smoke-only: bin/canary missing — run 'make build' first" >&2; \
		exit 1; \
	fi
	CANARY_SMOKE_STRICT=$(SMOKE_STRICT) SPX_EXPECTED_REACHABLE=$(SPX_EXPECTED_REACHABLE) ./scripts/with-gateway-lock.sh ./scripts/wire-smoke.sh bin/canary bin/wire-assert

smoke: build smoke-only ## Wire-level smoke vs. reachable TWS/Gateway (rebuilds bin/canary; SKIP if no gateway)

# Risk-triggered Gateway sanity check for connection, subscription, or broker
# wire changes. It is intentionally absent from the generic commit and release
# paths; pure logic, docs, release tooling, and SPA changes stay hermetic.
smoke-fast: build smoke-build ## Fast risk-triggered wire smoke: boot + quote + account (~15s)
	CANARY_SMOKE_FAST=1 CANARY_SMOKE_STRICT=$(SMOKE_STRICT) ./scripts/with-gateway-lock.sh ./scripts/wire-smoke.sh bin/canary bin/wire-assert

release-binaries: ## Cross-compile canonical read-only/trading tarballs and the read-only MCPB
	$(call require-release-version,$@)
	@if ! git rev-parse --verify --quiet "refs/tags/$(RELEASE_VERSION)^{commit}" >/dev/null; then \
		echo "release-binaries: tag $(RELEASE_VERSION) does not exist; run \`make release RELEASE_VERSION=$(RELEASE_VERSION)\` first" >&2; \
		exit 1; \
	fi
	GOFLAGS= go run ./internal/cmd/release-check with-tag "$(RELEASE_VERSION)" \
		"$(CURDIR)/scripts/build-release-artifacts.sh" all "$(RELEASE_VERSION)" "$(abspath $(DIST_DIR))" \
		"$(RELEASE_TARGETS)" "$(RELEASE_BUILD_JOBS)" "$(STRIP_LDFLAGS)"
	@echo
	@echo "Built artefacts in $(DIST_DIR)/:"
	@ls -la $(DIST_DIR)

release-mcpb: ## Build the cross-platform MCP Bundle from release tarballs
	$(call require-release-version,$@)
	GOFLAGS= go run ./internal/cmd/release-check with-tag "$(RELEASE_VERSION)" \
		"$(CURDIR)/scripts/build-release-artifacts.sh" mcpb "$(RELEASE_VERSION)" "$(abspath $(DIST_DIR))" \
		"$(RELEASE_TARGETS)" "$(RELEASE_BUILD_JOBS)" "$(STRIP_LDFLAGS)"

release-checksums: ## Sign SHA256SUMS for tarballs and MCPB assets
	$(call require-release-version,$@)
	GOFLAGS= go run ./internal/cmd/release-check with-tag "$(RELEASE_VERSION)" \
		"$(CURDIR)/scripts/build-release-artifacts.sh" checksums "$(RELEASE_VERSION)" "$(abspath $(DIST_DIR))" \
		"$(RELEASE_TARGETS)" "$(RELEASE_BUILD_JOBS)" "$(STRIP_LDFLAGS)"

# The published payload set is fixed by the release contract — four targets
# x read-only/trading tarballs plus the versioned and floating MCPB — and is
# never a function of what matrix the caller asked for. Counting assets is not
# enough: six correct files plus four duplicates also counts to ten, so the
# gate compares exact names. Both the pre-tag proof in _release-run and the
# pre-publication proof in _release-publish run this one authority.
release-payload-inventory-check:
	@GOFLAGS= go run ./internal/cmd/release-check payload-inventory "$(RELEASE_VERSION)" "$(abspath $(DIST_DIR))"

release-registry-server: ## Generate and validate dist/server.json for MCP Registry publishing
	$(call require-release-version,$@)
	@GOFLAGS= go run ./internal/cmd/release-check build-registry-server "$(RELEASE_VERSION)" "$(DIST_DIR)" "$(MCP_PUBLISHER)"

registry-login: ## Refresh MCP Registry auth token (default: GitHub device flow)
	$(MCP_PUBLISHER) login $(MCP_REGISTRY_LOGIN_METHOD)

homebrew-tap-update: ## Update osauer/homebrew-tap Formula/canary.rb from a published release's SHA256SUMS
	$(call require-release-version,$@)
	GOFLAGS= go run ./internal/cmd/release-check homebrew-tap "$(RELEASE_VERSION)"

release-auth-preflight: ## Fail-fast signing key + gh auth + registry fallback preconditions
	@go run ./internal/cmd/release-sign-ed25519 \
		-public internal/update/release-signing-key.ed25519.pem -check-key
	MCP_REGISTRY_AUTO_LOGIN=$(MCP_REGISTRY_AUTO_LOGIN) \
		GOFLAGS= go run ./internal/cmd/release-check auth-preflight "$(MCP_PUBLISHER)" "$(MCP_REGISTRY_LOGIN_METHOD)"

release-origin-check:
	@GOFLAGS= go run ./internal/cmd/release-check origin

release-ci-wait: ## Require exact-HEAD success from every source-controlled push-to-main workflow
	$(MAKE) release-origin-check
	@command -v gh >/dev/null 2>&1 || { echo "release-ci-wait: gh CLI not on PATH" >&2; exit 1; }
	@GOFLAGS= go run ./internal/cmd/release-ci-wait \
		-contract scripts/release-ci-contract.json \
		-sha "$$(git rev-parse HEAD)" -branch "$(MAIN_BRANCH)" -event push \
		-poll "$(RELEASE_CI_POLL)" -timeout "$(RELEASE_CI_TIMEOUT)"

_release-ci-wait-historical:
	$(call release-guard,$@)
	@if [ "$(MAKELEVEL)" -lt 1 ] || [ "$(RELEASE_PIPELINE_ENTRY)" != "release-resume" ]; then \
		echo "_release-ci-wait-historical: internal resume helper; invoke 'make release-resume RELEASE_VERSION=vX.Y.Z'" >&2; \
		exit 1; \
	fi
	$(MAKE) release-origin-check
	@command -v gh >/dev/null 2>&1 || { echo "_release-ci-wait-historical: gh CLI not on PATH" >&2; exit 1; }
	@release_sha=$$(git rev-parse --verify "refs/tags/$(RELEASE_VERSION)^{commit}") || { \
		echo "_release-ci-wait-historical: cannot resolve release tag $(RELEASE_VERSION)" >&2; \
		exit 1; \
	}; \
	GOFLAGS= go run ./internal/cmd/release-ci-wait \
		-contract scripts/release-ci-contract.json -historical \
		-sha "$$release_sha" -branch "$(MAIN_BRANCH)" -event push \
		-poll "$(RELEASE_CI_POLL)" -timeout "$(RELEASE_CI_TIMEOUT)"

# Keep the mutable main-ref assertion separate from exact-SHA Actions evidence:
# release-resume must verify the tagged SHA even after its owning branch advances.
release-main-candidate-check:
	@GOFLAGS= go run ./internal/cmd/release-check main-candidate "$(MAIN_BRANCH)"

release-controller-source-check:
	$(MAKE) release-origin-check
	@GOFLAGS= go run ./internal/cmd/release-check source --mode controller "$(RELEASE_VERSION)"

# The registry workflow checks out github.workflow_sha, which is the tag commit
# on a release publication and the dispatch ref head on a manual heal. Its
# anchor therefore follows the trigger, and only this target takes it from the
# caller; every other source proof names one fixed mode.
release-source-mode-check:
	$(MAKE) release-origin-check
	@GOFLAGS= go run ./internal/cmd/release-check source --mode "$(RELEASE_SOURCE_MODE)" "$(RELEASE_VERSION)"

release-tag-candidate-check:
	$(MAKE) release-origin-check
	@GOFLAGS= go run ./internal/cmd/release-check tag "$(RELEASE_VERSION)"

release-plugin-tag-candidate-check:
	$(MAKE) release-origin-check
	@GOFLAGS= go run ./internal/cmd/release-check tag --plugin "$(RELEASE_VERSION)"

release-github-candidate-check:
	$(MAKE) release-origin-check
	$(MAKE) release-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	@GOFLAGS= go run ./internal/cmd/release-check github-release "$(RELEASE_VERSION)" "$(DIST_DIR)"

release-github-assets: ## Hydrate and verify the exact signed asset set from an existing GitHub release
	$(call require-release-version,$@)
	$(MAKE) release-source-mode-check RELEASE_VERSION=$(RELEASE_VERSION)
	@GOFLAGS= go run ./internal/cmd/release-check hydrate-assets "$(RELEASE_VERSION)" "$(abspath $(DIST_DIR))"
	$(MAKE) release-github-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)

registry-publish: ## Recover registry publication from an exact tagged release worktree
	$(call release-guard,$@)
	$(call require-release-version,$@)
	$(MAKE) release-controller-source-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-origin-check
	$(MAKE) release-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-plugin-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-github-assets RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) _release-ci-wait-historical RELEASE_PIPELINE_ENTRY=release-resume RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-registry-server RELEASE_VERSION=$(RELEASE_VERSION)
	MCP_REGISTRY_AUTO_LOGIN=$(MCP_REGISTRY_AUTO_LOGIN) MCP_REGISTRY_LOGIN_METHOD=$(MCP_REGISTRY_LOGIN_METHOD) \
		GOFLAGS= go run ./internal/cmd/release-check registry-publish "$(MCP_PUBLISHER)" "$(DIST_DIR)/server.json"

registry-publish-verify-first: ## Release-only: wait for Actions OIDC, then fall back to direct login + publish
	$(call release-guard,$@)
	$(call require-release-version,$@)
	$(MAKE) release-controller-source-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-origin-check
	$(MAKE) release-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-plugin-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	@# Primary path (entry=release): dist/ holds the set this pipeline just
	@# built, checksummed, signed, and uploaded; release-github-candidate-check
	@# proves GitHub's asset inventory, per-asset sha256 digests, signed
	@# SHA256SUMS bytes, and release body all equal that local set, so byte
	@# re-hydration of ~130MB adds no evidence and ~3 min. Resume/recovery entries keep full hydration because their
	@# local dist/ cannot be trusted to match the published release.
	$(if $(filter release,$(RELEASE_PIPELINE_ENTRY)),$(MAKE) release-github-candidate-check RELEASE_VERSION=$(RELEASE_VERSION),$(MAKE) release-github-assets RELEASE_VERSION=$(RELEASE_VERSION))
	$(MAKE) _release-ci-wait-historical RELEASE_PIPELINE_ENTRY=release-resume RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-registry-server RELEASE_VERSION=$(RELEASE_VERSION)
	@GOFLAGS= go run ./internal/cmd/release-check registry-verify-first "$(RELEASE_VERSION)" \
		"$(DIST_DIR)/server.json" \
		make --no-print-directory registry-publish \
		RELEASE_VERSION="$(RELEASE_VERSION)" DIST_DIR="$(DIST_DIR)" \
		MCP_PUBLISHER="$(MCP_PUBLISHER)" MCP_REGISTRY_AUTO_LOGIN="$(MCP_REGISTRY_AUTO_LOGIN)" \
		MCP_REGISTRY_LOGIN_METHOD="$(MCP_REGISTRY_LOGIN_METHOD)"

# Compose the GitHub Release notes by substituting __VERSION__ and
# __HIGHLIGHTS__ in the install-header template, then appending the
# matching CHANGELOG.md entry. __HIGHLIGHTS__ is pulled from the entry's
# `### What's new` section, so the release body's top stanza is mechanically
# derived from CHANGELOG — no second place to drift. The release is created
# as an empty staged draft, its assets uploaded in parallel, the complete set
# verified in place, and only then flipped to published:
# the publication event — and the registry OIDC workflow it triggers — never
# sees a partial upload, which is also what makes the parallel upload safe.
# The flip sets GitHub's Latest mark only when this is the highest stable
# version published (internal/cmd/release-check latest, decided before the draft
# exists and fatal when GitHub's list cannot be read), so a maintenance
# release never moves install.sh or the /releases/latest links off the newest
# line.
# Stale drafts from an interrupted attempt are pruned first; published
# releases are never touched by the prune.
_release-publish:
	$(call release-guard,$@)
	@if [ "$(MAKELEVEL)" -lt 1 ]; then \
		echo "_release-publish: internal pipeline helper; invoke 'make release RELEASE_VERSION=vX.Y.Z'" >&2; \
		exit 1; \
	fi
	@case "$(RELEASE_PIPELINE_ENTRY)" in \
		release|release-resume) ;; \
		*) echo "_release-publish: invalid internal pipeline entry" >&2; exit 1 ;; \
	esac
	$(call require-release-version,$@)
	$(if $(filter release,$(RELEASE_PIPELINE_ENTRY)),$(MAKE) release-ci-wait,$(MAKE) _release-ci-wait-historical RELEASE_PIPELINE_ENTRY=release-resume)
	$(MAKE) release-payload-inventory-check RELEASE_VERSION=$(RELEASE_VERSION)
	@cd "$(DIST_DIR)" && shasum -a 256 -c SHA256SUMS
	@command -v gh >/dev/null 2>&1 || { echo "_release-publish: gh CLI not on PATH; brew install gh" >&2; exit 1; }
	$(if $(filter release,$(RELEASE_PIPELINE_ENTRY)),$(MAKE) changelog-lint RELEASE_VERSION=$(RELEASE_VERSION),$(MAKE) changelog-lint-historical RELEASE_VERSION=$(RELEASE_VERSION) RELEASE_SOURCE_DIR="$(RELEASE_SOURCE_DIR)")
	@GOFLAGS= go run ./internal/cmd/release-check publish-github-release "$(RELEASE_VERSION)" "$(DIST_DIR)" "$${MESSAGE:-$(RELEASE_VERSION)}"

changelog-check: _release-check-bin ## Verify CHANGELOG.md has no template or maintainer-process leakage
	@"$(RELEASE_CHECK_BIN)" changelog-public

# A root-level scratch page with real
# margin/net-liq figures once shipped in the v1.9.0 tag and needed a history
# rewrite. Fails on root HTML, *lab*.html / *scratch* names, and IBKR
# account IDs (U/DU + 6-9 digits) in every tracked file, including tests
# and binary blobs, and on current holdings and the live book's net
# liquidation value and cash balances named in tracked text (the money
# check); those denylists are read from the
# running daemon (internal/cmd/account-data), never from daemon.db itself, so CI
# and contributor machines skip them.
account-data-check: ## No IBKR account data, holdings, money figures, or scratch pages in tracked files
	@./scripts/check-no-account-data.sh
	@./scripts/check-no-account-data_test.sh

changelog-lint: ## Validate the topmost CHANGELOG.md entry matches RELEASE_VERSION and has required shape
	$(call require-release-version,$@)
	@GOFLAGS= go run ./internal/cmd/release-check changelog-entry --path CHANGELOG.md "$(RELEASE_VERSION)"

release-cadence-check: ## Warn when a minor or major release follows the previous one too soon; never fails for it
	$(call require-release-version,$@)
	@GOFLAGS= go run ./internal/cmd/release-check cadence "$(RELEASE_VERSION)"

changelog-lint-historical:
	@if [ -z "$(RELEASE_VERSION)" ] || [ -z "$(RELEASE_SOURCE_DIR)" ]; then \
		echo "changelog-lint-historical: release version and immutable source are required" >&2; \
		exit 1; \
	fi
	@GOFLAGS= go run ./internal/cmd/release-check changelog-entry --historical --path "$(RELEASE_SOURCE_DIR)/CHANGELOG.md" "$(RELEASE_VERSION)"

all: build test ## build + test

version: ## Print the version string the next build would embed
	@echo "VERSION=$(VERSION)"
	@echo "COMMIT=$(COMMIT)"
	@echo "DATE=$(DATE)"

# Tag and push a new release. RELEASE_VERSION is a separate variable from
# build-time VERSION (which auto-derives from git describe and is always
# populated) so the "missing arg" guard actually fires.
#
# Guards against the foot-guns:
# - missing RELEASE_VERSION arg
# - dirty working tree (would bake "-dirty" into the binary)
# - origin/<MAIN_BRANCH> contains commits HEAD lacks (release would omit
#   already-landed work)
# - tag already exists locally or on origin
# release-candidate: privacy gate, stamps, static lint/docs parity, TWS
# simulator & quiet-save limits → push (starts the exact full Actions matrix) → Actions wait.
# release: refuse a commit not on origin or not green → the same local checks
# → store-compat + stamped build → recoverable local tag/artifact assembly → final Actions/main recheck → atomic tag publish → plugin tag →
# staged draft GitHub release → MCP Registry & self-update proof → Homebrew tap.
# The pipeline body (_release-run) executes in a detached worktree checked out
# at the operator's committed HEAD, so this checkout stays free for concurrent
# work and local edits can never leak into release artifacts.
release-candidate: ## Check committed HEAD, push it to its release branch and wait for green hosted CI: make release-candidate RELEASE_VERSION=vX.Y.Z
	$(call release-guard,$@)
	$(call require-release-version,$@)
	@GOFLAGS= go run ./internal/cmd/release-check preflight-release "$(RELEASE_VERSION)" "$(MAIN_BRANCH)"
	@GOFLAGS= go run ./internal/cmd/release-check with-release-worktree "$(RELEASE_VERSION)" "$(RELEASE_WORKTREE_ROOT)" -- \
		$(MAKE) -C __WORKTREE__ _release-candidate-run RELEASE_PIPELINE_ENTRY=release-candidate RELEASE_VERSION=$(RELEASE_VERSION) \
		$(if $(wildcard bin/mcp-publisher),MCP_PUBLISHER=$(CURDIR)/bin/mcp-publisher)

release: ## Cut a release of a commit release-candidate proved: make release RELEASE_VERSION=vX.Y.Z [MESSAGE="..."]
	$(call release-guard,$@)
	$(call require-release-version,$@)
	@GOFLAGS= go run ./internal/cmd/release-check preflight-release "$(RELEASE_VERSION)" "$(MAIN_BRANCH)"
	@# Nothing is pushed from this checkout, and nothing starts for a commit
	@# hosted CI has not passed: a red or unpushed one is refused here.
	@$(MAKE) release-main-candidate-check || { echo "release: run make release-candidate RELEASE_VERSION=$(RELEASE_VERSION) first" >&2; exit 1; }
	$(MAKE) release-ci-wait
	@MESSAGE="$${MESSAGE:-$(RELEASE_VERSION)}" GOFLAGS= go run ./internal/cmd/release-check with-release-worktree \
		"$(RELEASE_VERSION)" "$(RELEASE_WORKTREE_ROOT)" -- \
		$(MAKE) -C __WORKTREE__ _release-run RELEASE_PIPELINE_ENTRY=release RELEASE_VERSION=$(RELEASE_VERSION) \
		$(if $(wildcard bin/mcp-publisher),MCP_PUBLISHER=$(CURDIR)/bin/mcp-publisher)

# The primary tag push is the pipeline's irreversible boundary: plugin tag,
# GitHub release, and registry publication follow it, and a failure in any of
# them used to strand a pushed tag that `make release` then refuses. Resume
# re-enters exactly at that boundary. Local and broker gates do not re-run,
# but the tagged SHA's immutable, tag-era Actions evidence is re-verified
# before any publication leg; this rejects tags that were not produced from a
# fully green candidate. Recovery executes the current committed owning-branch
# controller while keeping a second clean worktree as immutable tag source.
# An existing GitHub release is staged from its published signed assets and
# verified byte-for-byte; only an absent release gets a fresh local assembly.
# Notes and Registry metadata are rendered from tag blobs. A partial or
# mismatched GitHub release fails loudly instead of being clobbered.
release-resume: ## Resume a release interrupted after its tag was pushed: make release-resume RELEASE_VERSION=vX.Y.Z
	$(call release-guard,$@)
	$(call require-release-version,$@)
	@GOFLAGS= go run ./internal/cmd/release-check preflight-resume "$(RELEASE_VERSION)" "$(MAIN_BRANCH)"
	@MESSAGE="$${MESSAGE:-$(RELEASE_VERSION)}" GOFLAGS= go run ./internal/cmd/release-check with-resume-worktrees \
		"$(RELEASE_VERSION)" "$(RELEASE_WORKTREE_ROOT)" -- \
		$(MAKE) -C __CONTROLLER_WT__ _release-resume-run RELEASE_PIPELINE_ENTRY=release-resume \
		RELEASE_VERSION=$(RELEASE_VERSION) RELEASE_SOURCE_DIR=__SOURCE_WT__ \
		$(if $(wildcard bin/mcp-publisher),MCP_PUBLISHER=$(CURDIR)/bin/mcp-publisher)

_release-resume-run:
	$(call release-guard,$@)
	@if [ "$(MAKELEVEL)" -lt 1 ] || [ "$(RELEASE_PIPELINE_ENTRY)" != "release-resume" ]; then \
		echo "_release-resume-run: internal pipeline body; invoke 'make release-resume RELEASE_VERSION=vX.Y.Z'" >&2; \
		exit 1; \
	fi
	$(call require-release-version,$@)
	@GOFLAGS= go run ./internal/cmd/release-check verify-resume-source "$(RELEASE_VERSION)" "$(RELEASE_SOURCE_DIR)"
	$(MAKE) release-controller-source-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-auth-preflight
	$(MAKE) _release-ci-wait-historical RELEASE_PIPELINE_ENTRY=release-resume
	$(MAKE) release-origin-check
	$(MAKE) release-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	@release_state=$$(GOFLAGS= go run ./internal/cmd/release-check github-state "$(RELEASE_VERSION)") || exit 1; \
	if [ "$$release_state" = existing ]; then \
		$(MAKE) release-github-assets RELEASE_VERSION=$(RELEASE_VERSION); \
	elif [ "$$release_state" = absent ]; then \
		$(MAKE) release-binaries RELEASE_VERSION=$(RELEASE_VERSION); \
	else \
		echo "release-resume: internal GitHub release state is invalid" >&2; exit 1; \
	fi; \
	printf '%s\n' "$$release_state" >"$(DIST_DIR)/.canary-resume-github-state"
	@GOFLAGS= go run ./internal/cmd/release-check ensure-plugin-tag "$(RELEASE_VERSION)" "$(RELEASE_SOURCE_DIR)" "$${MESSAGE:-$(RELEASE_VERSION)}"
	$(MAKE) _release-ci-wait-historical RELEASE_PIPELINE_ENTRY=release-resume
	$(MAKE) release-origin-check
	$(MAKE) release-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	@GOFLAGS= go run ./internal/cmd/release-check ensure-plugin-tag --push "$(RELEASE_VERSION)" "$(RELEASE_SOURCE_DIR)" "$${MESSAGE:-$(RELEASE_VERSION)}"
	@resume_state=$$(cat "$(DIST_DIR)/.canary-resume-github-state" 2>/dev/null || true); \
	case "$$resume_state" in \
	existing) echo "release-resume: existing GitHub release already verified" ;; \
	absent) \
		msg="$${MESSAGE:-$(RELEASE_VERSION)}"; \
		$(MAKE) _release-publish RELEASE_PIPELINE_ENTRY=release-resume RELEASE_VERSION=$(RELEASE_VERSION) RELEASE_SOURCE_DIR="$(RELEASE_SOURCE_DIR)" MESSAGE="$$msg" ;; \
	*) \
		echo "release-resume: internal GitHub release state is missing or invalid" >&2; \
		exit 1 ;; \
	esac
	$(MAKE) release-github-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-plugin-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) registry-publish-verify-first RELEASE_PIPELINE_ENTRY=release-resume RELEASE_VERSION=$(RELEASE_VERSION)
	@GOFLAGS= go run ./internal/cmd/release-check public-self-update "$(RELEASE_VERSION)"
	@GOFLAGS= go run ./internal/cmd/release-check homebrew-tap --skip-if-older "$(RELEASE_VERSION)"
	@echo
	@echo "Resumed $(RELEASE_VERSION):"
	@echo "  https://github.com/osauer/canary/releases/tag/$(RELEASE_VERSION)"

# Internal: release pipeline body; runs inside the worktree created by
# `make release`. Deliberately not advertised in `make help`.
# The static and simulator legs of _release-checks, which holds the gate lock around
# all of them.
_release-local-gates: _release-check-bin
	@# Hosted exact-SHA CI owns the complete check and test matrix. Its static
	@# contract pins every required command, so do not repeat that full work
	@# locally here. Plugin validation remains local because hosted CI
	@# intentionally has no Claude CLI.
	$(MAKE) plugin-check
	@# The npm launcher downloads the release its own version names; hosted
	@# CI refuses a package version that differs from the plugin stamp.
	$(MAKE) npm-mcp-check
	@# Hosted CI mutates this commit with every spine patch; one that no
	@# longer applies fails there, so it is refused here first.
	$(MAKE) regression-spine-contract-check
	@# Fast static lint & docs parity before pushing HEAD to origin/$(MAIN_BRANCH):
	@# catches formatting, vet, staticcheck, modernize, docs, dependency, seam,
	@# protobuf, changelog, and HTML link regressions locally instead of
	@# waiting on hosted CI. docs-html-check writes into a temp dir so
	@# dist/ stays untouched for build-release-artifacts.sh.
	$(MAKE) -j$(CHECK_JOBS) gofmt-check vet-check staticcheck-check modernize-check docs-check go-dependencies-check repo-layout-check commit-graph-check broker-reach-check daemon-shape-check futu-proto-check ci-gate-scope-check pipeline-ratchet-check changelog-check test-sim-scope-check
	@tmp_pages=$$(mktemp -d "$${TMPDIR:-/tmp}/canary-release-pages.XXXXXX") || exit 1; \
	trap 'rm -rf "$$tmp_pages"' EXIT HUP INT TERM; \
	$(MAKE) docs-html-check PAGES_DIST_DIR="$$tmp_pages"
	@# The simulator tier drives the real daemon's order path against a
	@# simulated TWS on loopback (no broker, no network); hosted CI does not
	@# run it, so a tag never ships an order path it has not driven.
	$(MAKE) test-sim
	@# Gate work-compare to releases where daemon/store persistence code changed
	@# since the previous release tag; baseline is empty so no env overrides it.
	@if "$(RELEASE_CHECK_BIN)" store-compat-needed; then \
		$(MAKE) work-compare WORK_COMPARE_PREVIOUS=; \
	fi

# What a release commit must pass on this machine, before it is pushed and
# again before it is tagged.
_release-checks:
	@GOFLAGS= go run ./internal/cmd/release-check plugin-version claude-plugin/.claude-plugin/plugin.json "$(RELEASE_VERSION)"
	@if [ -n "$$(git status --porcelain)" ]; then \
		echo "_release-checks: release worktree is unexpectedly dirty" >&2; \
		git status --short >&2; \
		exit 1; \
	fi
	@# Auth preflight before any expensive step: gh auth goes stale
	@# between releases and used to surface only at the LAST pipeline
	@# legs (v2.0.0 stranded twice on registry-publish). Actions OIDC is
	@# the normal registry path; this checks gh plus the local device-code
	@# fallback in case the workflow does not deliver the released version.
	$(MAKE) release-auth-preflight
	@# Validate the CHANGELOG entry shape before any expensive step. A
	@# malformed entry (wrong version heading, missing ### What's new, or
	@# no Keep-a-Changelog subsection) fails here, not after refresh-spx /
	@# test / build / smoke have already run.
	$(MAKE) changelog-lint RELEASE_VERSION=$(RELEASE_VERSION)
	@# Non-patch releases change the public product surface enough that the
	@# static osauer.dev/canary pages must be synced and pushed before tagging.
	$(MAKE) release-site-check RELEASE_VERSION=$(RELEASE_VERSION)
	@# Refresh the S&P-500 membership list from Wikipedia. The release
	@# flow runs this on every cut so every tagged binary carries a
	@# current list; a same-day refresh that produces no diff is a no-op.
	@# A real diff fails the release here: the maintainer commits the
	@# membership update separately and re-runs `make release`, so the
	@# git tag and the binary's checked-in list stay in lockstep. This
	@# guard runs AFTER the dirty-tree check above so we can attribute a
	@# dirty tree to the refresh, not to stray edits.
	$(MAKE) refresh-spx-members
	@if [ -n "$$(git status --porcelain)" ]; then \
		echo "_release-checks: refresh-spx-members produced uncommitted changes." >&2; \
		echo "        in your main checkout: make refresh-spx-members, commit, then run \`make release-candidate\` again." >&2; \
		git status --short >&2; \
		exit 1; \
	fi
	@# Under the gate lock as one step, so no other gate starts between them.
	./scripts/with-gate-lock.sh release $(MAKE) _release-local-gates

# Internal: the body of `make release-candidate`. The push publishes the
# commit and starts hosted CI, so the privacy gate comes first.
_release-candidate-run: _release-check-bin
	$(call release-guard,$@)
	@[ "$(RELEASE_PIPELINE_ENTRY)" = release-candidate ] || { echo "$@: internal; run make release-candidate RELEASE_VERSION=vX.Y.Z" >&2; exit 1; }
	$(call require-release-version,$@)
	$(MAKE) release-origin-check
	$(MAKE) account-data-check
	$(MAKE) _release-checks
	@"$(RELEASE_CHECK_BIN)" candidate-receipt write "$(RELEASE_VERSION)"
	@# A warning, not a gate. It comes after the long gates so that their
	@# output does not bury it.
	$(MAKE) release-cadence-check
	git push --no-follow-tags origin HEAD:$(MAIN_BRANCH)
	$(MAKE) release-ci-wait

_release-run: _release-check-bin
	$(call release-guard,$@)
	@if [ "$(MAKELEVEL)" -lt 1 ] || [ "$(RELEASE_PIPELINE_ENTRY)" != "release" ]; then \
		echo "_release-run: internal pipeline body; invoke 'make release RELEASE_VERSION=vX.Y.Z'" >&2; \
		exit 1; \
	fi
	$(call require-release-version,$@)
	$(MAKE) release-origin-check
	$(MAKE) account-data-check
	@# Never replay _release-checks on the exact SHA+tree already proven by
	@# make release-candidate; verify the SHA-anchored local receipt and fall
	@# back to running _release-checks only when no matching receipt exists.
	@if ! "$(RELEASE_CHECK_BIN)" candidate-receipt verify "$(RELEASE_VERSION)"; then \
		$(MAKE) _release-checks; \
	fi
	@# Hosted CI runs no daemon against a store another build wrote. Run
	@# store-compat-check whenever daemon/store persistence code changed since
	@# the previous release tag (reusing the cached previous-release binary).
	@if "$(RELEASE_CHECK_BIN)" store-compat-needed; then \
		./scripts/with-gate-lock.sh release $(MAKE) store-compat-check STORE_COMPAT_PREVIOUS=; \
	fi
	@# The release is hermetic: no broker session, order or preview. What it
	@# therefore leaves unproven is that the shipped binary talks to IBKR; run
	@# `make smoke-fast` when the release touched the wire path.
	@# Stamp the version explicitly: git describe cannot see the tag yet.
	$(MAKE) build VERSION=$(RELEASE_VERSION)
	$(MAKE) release-main-candidate-check
	@msg="$${MESSAGE:-$(RELEASE_VERSION)}"; \
	git tag -a $(RELEASE_VERSION) -m "$$msg"
	@$(MAKE) release-binaries RELEASE_VERSION=$(RELEASE_VERSION) || { \
		git tag -d $(RELEASE_VERSION) >/dev/null 2>&1; \
		exit 1; \
	}
	@# Assembly proves only that it built what it was asked for. Prove the
	@# fixed published inventory BEFORE the irreversible tag push, so a
	@# narrowed matrix fails while the tag is still a deletable local ref
	@# rather than stranding a public tag in the resume lane.
	@$(MAKE) release-payload-inventory-check RELEASE_VERSION=$(RELEASE_VERSION) || { \
		git tag -d $(RELEASE_VERSION) >/dev/null 2>&1; \
		exit 1; \
	}
	@# Artifact assembly can take long enough for a manual Actions rerun to
	@# start. Re-prove the latest attempts and mutable main ref immediately
	@# before the atomic remote tag push; remove the recoverable local tag if
	@# either final authority check fails.
	@$(MAKE) release-ci-wait || { \
		git tag -d $(RELEASE_VERSION) >/dev/null 2>&1; \
		exit 1; \
	}
	@$(MAKE) release-main-candidate-check || { \
		git tag -d $(RELEASE_VERSION) >/dev/null 2>&1; \
		exit 1; \
	}
	$(MAKE) release-origin-check
	git push --no-follow-tags --atomic origin HEAD:$(MAIN_BRANCH) $(RELEASE_VERSION)
	$(MAKE) release-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	@GOFLAGS= go run ./internal/cmd/release-check ensure-plugin-tag --push "$(RELEASE_VERSION)" "." "$${MESSAGE:-$(RELEASE_VERSION)}"
	@msg="$${MESSAGE:-$(RELEASE_VERSION)}"; \
	$(MAKE) _release-publish RELEASE_PIPELINE_ENTRY=release RELEASE_VERSION=$(RELEASE_VERSION) MESSAGE="$$msg"
	$(MAKE) release-github-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-plugin-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) registry-publish-verify-first RELEASE_PIPELINE_ENTRY=release RELEASE_VERSION=$(RELEASE_VERSION)
	@GOFLAGS= go run ./internal/cmd/release-check public-self-update "$(RELEASE_VERSION)"
	@GOFLAGS= go run ./internal/cmd/release-check homebrew-tap --skip-if-older "$(RELEASE_VERSION)"
	@echo
	@echo "Released $(RELEASE_VERSION):"
	@echo "  https://github.com/osauer/canary/releases/tag/$(RELEASE_VERSION)"
	@echo
	@echo "Verify:"
	@echo "  bin/canary version"
	@echo "  test ! -e bin/ibkr && test ! -L bin/ibkr"
	@echo "  gh release view $(RELEASE_VERSION) --repo github.com/osauer/canary --json assets -q '.assets[].name'"
	@plugin_name=$$(sed -n 's/^[[:space:]]*"name":[[:space:]]*"\([^"]*\)".*/\1/p' claude-plugin/.claude-plugin/plugin.json | head -n1); \
	echo "  gh api repos/osauer/canary/git/refs/tags/$$plugin_name--$(RELEASE_VERSION) --jq '.object.sha'"
