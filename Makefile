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

# `-s -w` strip the external symbol table and DWARF debug info. Cuts the
# binary by ~32% (9.6 MB → 6.5 MB on darwin/arm64). Go runtime keeps its
# own function metadata so panic stack traces remain readable; what's
# lost is delve symbolication, `go tool nm`/`objdump`, and external
# profilers that read external symbols. Startup time is unchanged —
# this is a size optimisation, not a speed one.
STRIP_LDFLAGS = -s -w

LDFLAGS = $(STRIP_LDFLAGS) -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)
# Local builds are broker-write capable by default (2026-06-10 decision):
# the developer machine always gets the trading binary, so a plain
# `make install` can no longer silently downgrade a trading install.
# Public release artefacts build BOTH variants explicitly in
# scripts/build-release-target.sh; `make build GO_TAGS=""` still produces
# a read-only binary (and says so via the banner below).
GO_TAGS ?= trading
GO_BUILD_TAGS = $(if $(strip $(GO_TAGS)),-tags '$(GO_TAGS)',)

# Every local build, test and gate compiles path-independent (owner
# instruction 2026-10-07 09:49 CEST): with -trimpath the worktrees, each at its
# own path, share Go build-cache entries instead of each adding its own copy.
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

# v2 maintenance releases come from release/2.x; the go.mod major releases
# from main, and make release refuses any other major. A v3 fix after v4.0.0
# needs a release/3.x line here. Callers cannot retarget this pinned variable.
MAIN_BRANCH ?= $(if $(filter v2.%,$(RELEASE_VERSION)),release/2.x,main)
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
MCP_PUBLISHER ?= $(if $(wildcard bin/mcp-publisher),bin/mcp-publisher,mcp-publisher)
RELEASE_WORKTREE_ROOT ?= $(abspath $(CURDIR)/..)
MCP_REGISTRY_AUTO_LOGIN ?= 1
MCP_REGISTRY_LOGIN_METHOD ?= github
STORE_COMPAT_PREVIOUS ?=

.PHONY: help test-sim test-sim-scoped test-sim-scope-check gate-lock-contract-check store-compat-check ci-gate-scope-check broker-reach-check opend-sim futu-proto-check futu-proto-regen regression-spine-check regression-spine-contract-check build install _install-built restart-daemon uninstall test test-pkg test-support test-internal test-daemon test-daemon-default test-daemon-trading test-integration test-integration-live trading-package-scope-check clean install-plugin install-plugin-refresh install-skill uninstall-skill all check check-fast commit-check product-identity-check go-dependencies-check go-doc-check layout-guard-check layout-check go-doc-shape-check go-doc-complete-check go-doc-surface-check consumer-build-check listing-image-check gofmt-check vet-check staticcheck-check govulncheck-check fmt app-check app-log-contract-check scheduled-monitor-check app-contract-check app-syntax-check app-browser-helper-check app-auth-check app-behavior-check app-service-worker-check app-render-check remote-relay-check npm-mcp-check release-packaging-check app-refresh app-refresh-smoke app-smoke app-smoke-read-only release _release-run _release-publish release-resume _release-resume-run release-binaries release-mcpb release-checksums release-payload-inventory-check release-registry-server registry-login homebrew-tap-update release-auth-preflight release-origin-check release-ci-wait _release-ci-wait-historical release-main-candidate-check release-source-candidate-check release-controller-source-check release-source-mode-check release-tag-candidate-check release-plugin-tag-candidate-check release-github-candidate-check release-github-assets registry-publish registry-publish-verify-first release-verify release-smoke release-site-check smoke smoke-build smoke-contract-check smoke-only smoke-fast version plugin-check plugin-icon plugin-listing-check parity-check modernize modernize-check refresh-spx-members refresh-fund-sectors hook-version-check registry-version-check changelog-check changelog-lint changelog-lint-historical docs-html-check pages-build pages-coverage account-data-check hook-behavior-check agent-config-check docs-translations-check

help: ## List available targets
	@awk 'BEGIN {FS = ":.*##"; print "Available targets (default: help):\n"} \
		/^[a-zA-Z][a-zA-Z0-9_-]+:.*##/ { printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2 }' \
		$(MAKEFILE_LIST)
	@echo
	@echo "Common flow:  make fmt && make test && make build   (test already runs check)"
	@echo "Daemon flow:  make restart-daemon   (builds, installs, and activates; FORCE=1 adds canary restart --force)"
	@echo "Release flow: make release RELEASE_VERSION=vX.Y.Z   (clean committed HEAD; origin/$(MAIN_BRANCH) not ahead)"
	@echo "              tags + pushes + cross-compiles + creates GitHub Release with binaries attached"

regression-spine-check: ## Reintroduce selected historical bugs and prove the compact current tests kill them
	@$(LEG) regression-spine ./scripts/test-regression-spine.sh

regression-spine-contract-check: ## Verify the historical-regression manifest still names present focused tests and its mutations still apply
	@bash -n scripts/test-regression-spine.sh
	@./scripts/test-regression-spine.sh --contract-only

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
app-check: app-log-contract-check app-contract-check app-syntax-check app-browser-helper-check app-auth-check app-behavior-check app-service-worker-check ## Fast app gate: production logging + SPA contracts

app-log-contract-check: ## Reject production app log emitters without an explicit severity
	go run ./internal/cmd/app-log-audit -root .
	go test ./internal/cmd/app-log-audit

scheduled-monitor-check: ## Verify bounded, redacted scheduled log classification
	go test ./internal/cmd/log-monitor

# Go embedding accepts arbitrary bytes: a syntax error in app.js or
# service-worker.js still compiles, passes the substring-based contract
# tests, and ships a dead PWA (2026-07-12 review, F-01). This is the one
# non-Go binding dependency in `make check` — deliberate: a gate that
# self-skips when node is missing is not a gate. GitHub-hosted runners
# ship node, and local browser smokes already require it.
app-syntax-check: ## Embedded PWA assets parse: all internal/app/web/*.js (node --check) + manifest JSON
	@command -v node >/dev/null 2>&1 || { echo "app-syntax-check: node not found — this gate is binding, install Node.js" >&2; exit 1; }
	@found=0; for file in internal/app/web/*.js; do \
		[ -f "$$file" ] || continue; \
		found=1; \
		node --check "$$file" || exit; \
	done; \
	[ "$$found" -eq 1 ] || { echo "app-syntax-check: no internal/app/web/*.js files found" >&2; exit 1; }
	@node -e 'JSON.parse(require("fs").readFileSync("internal/app/web/manifest.webmanifest","utf8"))'
	@node scripts/check-app-icons.mjs

app-browser-helper-check: ## Browser launcher fails safely inside the macOS Codex sandbox
	@command -v node >/dev/null 2>&1 || { echo "app-browser-helper-check: node not found — this gate is binding, install Node.js" >&2; exit 1; }
	node --test scripts/lib-app-browser_test.mjs scripts/lib-app-read-only-smoke_test.mjs

app-auth-check: ## Execute browser credential-storage and crypto-less pairing contracts
	@command -v node >/dev/null 2>&1 || { echo "app-auth-check: node not found — this gate is binding, install Node.js" >&2; exit 1; }
	node --test internal/app/web/test/auth-credential.test.mjs

app-behavior-check: ## Execute production SPA modules for typed state, privacy, currency, protection, governance, and brief behavior
	@command -v node >/dev/null 2>&1 || { echo "app-behavior-check: node not found — this gate is binding, install Node.js" >&2; exit 1; }
	node --test internal/app/web/test/production-behavior.test.mjs

app-service-worker-check: ## Execute service-worker payload and fixed-navigation contracts in a Node VM
	@command -v node >/dev/null 2>&1 || { echo "app-service-worker-check: node not found — this gate is binding, install Node.js" >&2; exit 1; }
	node --test internal/app/web/test/service-worker.test.mjs

# The hosted transport relay is a production component (architecture.md)
# whose test suite was previously invoked by no gate — repo-wide green
# said nothing about it. The tests import only node: builtins plus the
# local worker module, so bare `node --test` mirrors the package's
# `npm test` without adding npm to the binding dependency surface.
remote-relay-check: ## Cloudflare remote-relay unit tests (node --test, no npm needed)
	@command -v node >/dev/null 2>&1 || { echo "remote-relay-check: node not found — this gate is binding, install Node.js" >&2; exit 1; }
	cd cloudflare/remote-relay && node --test test/*.test.js

npm-mcp-check: ## npx @osauer/canary-mcp launcher unit tests and version lockstep (node --test, no npm needed)
	@command -v node >/dev/null 2>&1 || { echo "npm-mcp-check: node not found — this gate is binding, install Node.js" >&2; exit 1; }
	@node --input-type=module -e 'import fs from "node:fs"; const npmVer = JSON.parse(fs.readFileSync("npm/canary-mcp/package.json","utf8")).version; const plgVer = JSON.parse(fs.readFileSync("claude-plugin/.claude-plugin/plugin.json","utf8")).version; if (!npmVer || !plgVer || npmVer !== plgVer) { console.error(`npm-mcp-check: npm/canary-mcp/package.json version (${npmVer}) != claude-plugin/.claude-plugin/plugin.json version (${plgVer}); keep them in lockstep`); process.exit(1); }'
	cd npm/canary-mcp && node --test test/*.test.js

release-packaging-check: ## Verify tag-isolated assembly, archive contents, release-pinned links, and release-gate fixtures
	RELEASE_PACKAGING_JOBS=$(RELEASE_PACKAGING_JOBS) ./scripts/check-release-packaging.sh
	@# release-site-check itself is release-time only (it needs RELEASE_VERSION
	@# and reads the real tree), so its fixture runs here to stay inside `check`.
	@./scripts/check-release-site-sync_test.sh
	@./scripts/canary-mcp_test.sh
	@./scripts/publish-npm-mcp_test.sh
	@./scripts/retry-transport_test.sh

# Static drift gate for the production asset boundary. Every root JavaScript
# file must be embedded, and every embedded module other than the standalone
# service worker must be reachable from app.js through static imports. This is
# a Node-only filesystem/source check: no browser, running app, or network.
app-contract-check: ## Embedded JavaScript set and app.js static-import graph stay in lockstep
	@command -v node >/dev/null 2>&1 || { echo "app-contract-check: node not found — this gate is binding, install Node.js" >&2; exit 1; }
	node --test --test-name-pattern='embedded app asset graph' internal/app/web/test/production-behavior.test.mjs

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
.PHONY: build-space-check build-space-contract-check timed-leg-contract-check
build-space-check: ## Below 8 GiB on a build filesystem, trim the Go build cache (least recently used first); never refuses
	@./scripts/check-build-space.sh

build-space-contract-check: ## Exercise the capacity trim with synthetic filesystem responses
	@./scripts/check-build-space_test.sh

timed-leg-contract-check: ## Prove the gate timer passes leg exit status through and records CPU time
	@./scripts/timed-leg_test.sh

# One full gate at a time on this machine, from any worktree: check, test
# and test-sim take scripts/with-gate-lock.sh around their heavy part, and a
# second gate waits for the first (owner, 2026-12-18 07:57 CET: "Add the
# lock"; two gates side by side failed timed scenarios at load 31 on 14 cores).
gate-lock-contract-check: ## Prove the gate lock serializes gates, lets a nested gate through and frees a dead or interrupted holder's lock
	@./scripts/with-gate-lock_test.sh

# Sessions leave their branch behind once the work is on local main; 150 had
# piled up by 2026-12-19. Run on demand, never from a gate: it deletes refs.
.PHONY: prune-branches prune-branches-contract-check
prune-branches: ## Delete local branches whose work is on local main, that no worktree uses and nobody touched for three days (DRY_RUN=1 only lists them)
	@./scripts/prune-branches.sh $(if $(DRY_RUN),--dry-run)

prune-branches-contract-check: ## Prove the branch pruner keeps unmerged, checked-out and recently touched branches
	@./scripts/prune-branches_test.sh

# Release tags are Go module versions: after the v4 layout landed, a v3.x.y
# release cut from main would tag a /v4 tree with a v3 number.
.PHONY: release-major-contract-check
release-major-contract-check: ## Prove a release is refused when its major differs from the module path in go.mod
	@./scripts/check-release-major_test.sh

# Keep the guard ahead of every major entrypoint, including independently run
# race legs. No cache is removed and no service is changed by this prerequisite.
build check test test-pkg test-support test-internal test-daemon test-daemon-default test-daemon-trading test-integration test-integration-live regression-spine-check trading-package-scope-check: build-space-check

# The daemon legs come first: they are the longest, and make starts
# prerequisites in order as job slots free. The timing summary prints on
# failure too, so a slow or failing leg is named either way.
#
# regression-spine-check is not part of this gate (2026-10-22, owner
# instruction to cut steps that do not verify the candidate). It mutates
# committed HEAD, so before a commit it re-proves the previous commit's
# tests, never the tree under test. It stays binding where HEAD is the
# candidate: CI's test-internal job on every pushed SHA, which the release
# waits for, and by hand before deleting a safety test (AGENTS.md).
test: ## Full gate: check + render + pkg, support, and daemon/integration tests (-race), overlapped
	@start=$$(date +%s); timing=$$(mktemp "$${TMPDIR:-/tmp}/canary-gate-timing.XXXXXX") || exit 1; \
	GATE_TIMING_FILE="$$timing" ./scripts/with-gate-lock.sh test $(MAKE) $(TEST_MAKEFLAGS) test-daemon check app-render-check test-pkg test-support store-compat-check \
		CHECK_DEPS='$(filter-out $(CHECK_TEST_LEGS),$(CHECK_DEPS))' CHECK_SIM=0 && \
	GATE_TIMING_FILE="$$timing" $(MAKE) test-sim-scoped; \
	status=$$?; $(LEG) --summary "$$timing" "$$start"; rm -f "$$timing"; exit $$status
	$(call gate-stamp,test)

# The store-compatibility gate: the candidate daemon must start on the store
# the previous build wrote, and the previous build on the store the candidate
# wrote, so an install can always be rolled back. Three daemons run through
# canary-sim (the TWS simulator, its own socket and state directory, no
# gateway, no public site); the candidate runs until it has published a
# regime snapshot of its own, about five minutes. Added 2026-11-24 after a
# build refused every start on the live store with a projection content
# mismatch that no unit test exercised, and its fix could not be rolled back.
# It runs in `make test` (the tier before an install) and in the release
# body before the tag; `make check` leaves it out, it builds the previous
# release and takes about five minutes. The previous build is the nearest
# v* tag; before installing over a build that is not a release, name the
# running build's commit: make store-compat-check
# STORE_COMPAT_PREVIOUS=<commit>. The release body sets it empty: its
# baseline is the previous release.
store-compat-check: ## Candidate starts on the previous build's store and the previous build on the candidate's (canary-sim, hermetic; STORE_COMPAT_PREVIOUS=<rev>, default the previous release)
	$(LEG) store-compat go run ./internal/cmd/store-compat $(if $(STORE_COMPAT_PREVIOUS),-previous $(STORE_COMPAT_PREVIOUS))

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
# turn CI red on a test. They joined one at a time after each miss: the
# trading daemon suite on 2026-10-23 (a cash-sweep test asserting a superseded
# decision), the rest on 2026-10-27 (an Edge route test in internal/app/apphttp
# broken by 19d91c1a kept CI red from 2026-10-24 to 2026-10-26).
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
CHECK_JOBS ?= 8
CHECK_TARGETS = $(CHECK_DEPS) ci-gate-scope-check agent-config-check regression-spine-contract-check go-dependencies-check broker-reach-check futu-proto-check modernize-check docs-check docs-html-check changelog-check account-data-check product-identity-check license-headers-check release-packaging-check smoke-contract-check app-log-contract-check scheduled-monitor-check app-contract-check app-syntax-check app-browser-helper-check app-auth-check app-behavior-check app-service-worker-check remote-relay-check npm-mcp-check go-doc-check gofmt-check vet-check staticcheck-check govulncheck-check
CHECK_TARGETS += prune-branches-contract-check release-major-contract-check plugin-listing-check build-space-contract-check timed-leg-contract-check test-sim-scope-check gate-lock-contract-check layout-guard-check layout-check go-doc-shape-check go-doc-complete-check go-doc-surface-check
CHECK_MAKEFLAGS = $(if $(filter 0,$(MAKELEVEL)),-j$(CHECK_JOBS),)
check: ## agent config/hooks + Go docs/format/vet/staticcheck/vulns + modernize/plugin/parity/docs/changelog/account/app checks + CI's Go test legs, then the simulator tier when the order path changed (binding pre-commit gate)
	./scripts/with-gate-lock.sh check $(LEG) check $(MAKE) $(CHECK_MAKEFLAGS) $(CHECK_TARGETS)
	@# After the parallel legs, not among them: the tier's 32 daemons would
	@# share the cores with the race legs and the scenarios' waits are timed.
	@# `make test` runs check beside its own legs, so it sets CHECK_SIM=0
	@# and runs the tier itself once they are done.
	$(if $(filter 0,$(CHECK_SIM)),,$(MAKE) test-sim-scoped)
	$(call gate-stamp,check)

check-fast: ## Fast inner-loop Go gate: gofmt + vet + staticcheck + cached non-daemon tests (use make check before commit)
	$(LEG) check-fast $(MAKE) $(CHECK_MAKEFLAGS) gofmt-check vet-check staticcheck-check test-internal test-pkg test-support

# The vendored OpenD definitions and the Go generated from them. The check binds
# files to pkg/futu/internal/pb/MANIFEST without protoc; only the regeneration
# (a developer action, and its own CI job) proves the code came from them.
futu-proto-check: ## Bind the vendored OpenD definitions and generated code to their manifest (needs no protoc)
	@./scripts/futu-proto_test.sh
	@./scripts/futu-proto.sh check

futu-proto-regen: ## Regenerate pkg/futu/internal/pb with the protoc the manifest names and rewrite the manifest
	@./scripts/futu-proto.sh regen

ci-gate-scope-check: ## Every make target the ci workflow runs is a check leg or a named CI-only target
	@set -eu; \
		ran="$$(sed -n 's/^[[:space:]]*\(run: \)\{0,1\}make \([a-z0-9-]*\).*/\2/p' .github/workflows/ci.yml | sort -u)"; \
		[ -n "$$ran" ] || { echo "ci-gate-scope-check: no make targets found in .github/workflows/ci.yml" >&2; exit 1; }; \
		missing=""; \
		for t in $$ran; do \
			case " check $(CHECK_TEST_LEGS) $(CI_ONLY_TARGETS) " in *" $$t "*) ;; *) missing="$$missing $$t";; esac; \
		done; \
		if [ -n "$$missing" ]; then \
			echo "ci-gate-scope-check: ci.yml runs make targets that make check does not:$$missing" >&2; \
			echo "add each to CHECK_TEST_LEGS, or to CI_ONLY_TARGETS with the reason check skips it" >&2; \
			exit 1; \
		fi

product-identity-check: ## Reject retired product/module/site/CLI/MCP identities outside reviewed continuity exceptions
	@./scripts/check-product-identity.sh
	@./scripts/check-product-identity_test.sh

.PHONY: license-headers-check
license-headers-check: ## Every hand-written source file (Go, shell, JS, Python, CSS, app HTML, Makefile, scripts) carries the copyright and SPDX lines
	@./scripts/check-license-headers_test.sh >/dev/null
	@./scripts/check-license-headers.sh

go-dependencies-check: ## Enforce the minimal product module and tidy isolated build-tool modules
	@./scripts/check-go-dependencies.sh

# Read routes that reach the IBKR connector outside the broker seam, found by
# a call graph over both product builds (tools/brokerreach). The list in
# internal/daemon/testdata/direct-ibkr-reads.txt only shrinks.
broker-reach-check: ## Hold the routes that read IBKR outside the broker seam to a list that only shrinks
	@# -count=1: the test loads its fixture through go list, which Go's test
	@# cache does not watch, so a cached pass could outlive a changed fixture.
	@GOWORK=off go -C tools test -count=1 ./brokerreach
	@GOWORK=off go -C tools run ./brokerreach

go-doc-check: ## Verify package and exported API documentation across all tracked Go build variants
	@go test -count=1 ./internal/cmd/go-doc-audit ./internal/cmd/go-doc-restore
	go run ./internal/cmd/go-doc-audit -check

# The repository's layout and Go documentation contract. Each target below
# is in CHECK_TARGETS except two, which run in CI: listing-image-check needs
# a container runtime, and consumer-build-check builds from a git archive of
# HEAD, so it proves a commit, not the working tree.
layout-guard-check: ## Pinned paths, repository paths named in docs, agent hook paths, and the layout scripts' fixture tests
	@./scripts/check-layout_test.sh
	@./scripts/check-layout.sh pinned
	@./scripts/check-layout.sh moved
	@node --test scripts/check-repo-paths_test.mjs >/dev/null
	@node scripts/check-repo-paths.mjs
	@./scripts/check-agent-hooks_test.sh
	@./scripts/check-agent-hooks.sh
	@./scripts/consumer-build_test.sh
	@./scripts/listing-image_test.sh
	@./scripts/listing-binary_test.sh
	@./scripts/importer-map_test.sh

layout-check: ## The layout: the root, the public packages and commands, and no Go under scripts/
	@./scripts/check-layout.sh layout

go-doc-shape-check: ## The package comment as go doc renders it: from one file, in doc.go, starting with the package or program name
	go run ./internal/cmd/go-doc-audit -check -rules shape

go-doc-complete-check: ## Every rendered comment ends a sentence or a code block and holds no backtick
	go run ./internal/cmd/go-doc-audit -check -rules complete

go-doc-surface-check: ## Public packages expose no internal type and each carries an example
	go run ./internal/cmd/go-doc-audit -check -rules surface

consumer-build-check: ## Target module: a consumer of the seven public packages at /v4 builds from a git archive of HEAD
	@./scripts/consumer-build.sh

listing-image-check: ## The MCP listing image: build the root Dockerfile from HEAD and probe it offline (needs a container runtime; CI runs it)
	@./scripts/listing-image.sh

gofmt-check: ## Verify tracked / non-gitignored Go files are gofmt'd
	@# `gofmt -l .` walks every subdirectory and trips on gitignored paths
	@# (Claude Code agent worktrees, /dist, etc.). `git ls-files` respects
	@# .gitignore by listing tracked + untracked-but-not-ignored files —
	@# the right scope for a pre-commit format gate.
	@#
	@# Filter out paths git knows about but that don't exist on disk
	@# (staged-for-deletion mid-commit), otherwise gofmt prints
	@# `lstat …: no such file or directory` to stderr for each one.
	@unformatted=$$( \
		git ls-files --cached --others --exclude-standard '*.go' | \
		while IFS= read -r f; do [ -e "$$f" ] && printf '%s\n' "$$f"; done | \
		xargs gofmt -l \
	); \
	if [ -n "$$unformatted" ]; then \
		echo "gofmt: the following files need formatting:"; \
		echo "$$unformatted"; \
		echo "fix with: make fmt"; \
		exit 1; \
	fi

# The Go analysers below take their package list from go-tracked-packages.sh:
# what `go list` matches, minus gitignored directories such as tmp/ probes,
# which `./...` would otherwise include (same scope as gofmt-check).
vet-check: ## Run go vet (both default and trading-tag builds)
	@set -e; \
		pkgs_default=$$(./scripts/go-tracked-packages.sh ./...); \
		pkgs_trading=$$(./scripts/go-tracked-packages.sh -tags trading ./...); \
		go vet $$pkgs_default & pid1=$$!; \
		go vet -tags trading $$pkgs_trading & pid2=$$!; \
		st=0; wait $$pid1 || st=1; wait $$pid2 || st=1; exit $$st

# Merge build results so helpers used only by trading are not falsely marked
# unused in the read-only build. Analysis and merge failures both remain fatal.
# Staticcheck stores source paths even with trimpath. Scope its cache to this
# invocation so results from another worktree cannot break the variant merge.
staticcheck-check: ## Run and merge staticcheck for default and trading builds
	@set -e; \
		dir=$$(mktemp -d "$${TMPDIR:-/tmp}/canary-staticcheck.XXXXXX"); \
		trap 'rm -rf "$$dir"' EXIT HUP INT TERM; \
		export STATICCHECK_CACHE="$$dir/cache"; \
		tool=$$(go -C tools tool -n staticcheck); \
		pkgs_default=$$(./scripts/go-tracked-packages.sh ./...); \
		pkgs_trading=$$(./scripts/go-tracked-packages.sh -tags trading ./...); \
		"$$tool" -f binary $$pkgs_default > "$$dir/default" & pid1=$$!; \
		"$$tool" -f binary -tags trading $$pkgs_trading > "$$dir/trading" & pid2=$$!; \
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
	@command -v claude >/dev/null 2>&1 || { echo "claude CLI not on PATH; install Claude Code or skip with: make check plugin-check= "; exit 1; }
	claude plugin validate --strict .
	claude plugin validate --strict claude-plugin
	@out=$$(claude plugin tag claude-plugin --dry-run --force 2>&1) || { \
		printf '%s\n' "$$out" >&2; \
		echo "plugin-check: the release tags the plugin with this command after the version tag is public; it must find the manifest" >&2; \
		exit 1; \
	}
	@$(MAKE) --no-print-directory hook-version-check
	@$(MAKE) --no-print-directory registry-version-check

# claude-plugin/ is what Anthropic's directory lists and the only copy of the
# plugin's files: its hooks, skill, launcher and plugin.json are edited there.
# plugin-listing-check proves the folder against the directory's checklist.

plugin-icon: ## Write the plugin's listing icon from the app icon, with no readable bytes (see scripts/plugin-icon.py)
	@python3 scripts/plugin-icon.py internal/app/web/icon-512.png claude-plugin/.claude-plugin/icon.png

plugin-listing-check: ## Prove claude-plugin/ meets the Claude directory's listing rules and matches its sources
	@./scripts/plugin-listing_test.sh

# Root server.json is the MCP Registry template: release-registry-server
# reads its name/description and stamps version/packages from
# RELEASE_VERSION into dist/server.json. The checked-in version field is
# therefore never published — which is exactly how it drifted to 1.6.1
# while the plugin shipped 1.9.0. Pin it to plugin.json so the release
# version bump touches both files or fails the gate.
registry-version-check: ## Ensure server.json tracks plugin.json and stays registry-publishable
	@command -v jq >/dev/null 2>&1 || { echo "jq missing on PATH; install jq or skip"; exit 1; }
	@reg=$$(jq -r '.version // empty' server.json); \
	plg=$$(jq -r '.version // empty' claude-plugin/.claude-plugin/plugin.json); \
	if [ -z "$$reg" ] || [ -z "$$plg" ] || [ "$$reg" != "$$plg" ]; then \
		echo "registry-version-check: server.json version ($$reg) != claude-plugin/.claude-plugin/plugin.json version ($$plg); keep them in lockstep" >&2; \
		exit 1; \
	fi
	@# The MCP Registry caps the description at 100 characters. That limit used
	@# to be enforced only by release-registry-server, which runs from the TAG
	@# and therefore after tagging and after the GitHub release: v2.8.0 crossed
	@# the irreversible boundary with a 118-character description and could
	@# never be registered. Checking the working tree here puts the same limit
	@# in `make check`, so an over-long description fails before it is ever
	@# committed, let alone tagged.
	@desc=$$(jq -r '.description // empty' server.json); \
	len=$$(printf '%s' "$$desc" | wc -m | tr -d ' '); \
	if [ -z "$$desc" ]; then \
		echo "registry-version-check: server.json has no description; the MCP Registry requires one" >&2; \
		exit 1; \
	fi; \
	if [ "$$len" -gt 100 ]; then \
		echo "registry-version-check: server.json description is $$len characters; the MCP Registry caps it at 100" >&2; \
		echo "  $$desc" >&2; \
		exit 1; \
	fi

# The pre-tool-use hook is a broker guardrail with real routing logic
# (read-only allowlists, write gates, composition checks). It shipped for
# weeks blocking the read-only `canary orders` journal view, caught only by
# a human. Table-driven behavior cases keep both failure directions gated:
# false-allow (agent reaches a write) and false-block (read paths break).
hook-behavior-check: ## Run table-driven allow/block cases against the broker hooks
	@bash scripts/canary-pre-tool-use_test.sh
	@HOOK_UNDER_TEST=.codex/hooks/canary-pre-tool-use.sh bash scripts/canary-pre-tool-use_test.sh

agent-config-check: hook-behavior-check ## Validate project agent config, hooks, and read-only reviewer roles
	@bash -n claude-plugin/hooks/canary-pre-tool-use.sh .codex/hooks/canary-pre-tool-use.sh
	@jq -e . .codex/hooks.json >/dev/null
	@go test ./internal/agentconfig/
	@if command -v codex >/dev/null 2>&1; then \
		read_decision=$$(codex execpolicy check --rules .codex/rules/canary.rules -- canary status --json | jq -r .decision); \
		write_decision=$$(codex execpolicy check --rules .codex/rules/canary.rules -- canary order cancel ORDER_ID --json | jq -r .decision); \
		human_only_decision=$$(codex execpolicy check --rules .codex/rules/canary.rules -- canary settings set trading.freeze=true | jq -r .decision); \
		commit_gate_decision=$$(codex execpolicy check --rules .codex/rules/canary.rules -- make commit-check | jq -r .decision); \
		offline_gate_decision=$$(codex execpolicy check --rules .codex/rules/canary.rules -- make check | jq -r .decision); \
		browser_gate_decision=$$(codex execpolicy check --rules .codex/rules/canary.rules -- make app-render-check | jq -r .decision); \
		browser_script_decision=$$(codex execpolicy check --rules .codex/rules/canary.rules -- node scripts/app-browser-smoke.mjs --browser chromium --round4-synthetic=true | jq -r .decision); \
		full_gate_decision=$$(codex execpolicy check --rules .codex/rules/canary.rules -- make test | jq -r .decision); \
		live_gate_decision=$$(codex execpolicy check --rules .codex/rules/canary.rules -- make restart-daemon | jq -r .decision); \
		smoke_decision=$$(codex execpolicy check --rules .codex/rules/canary.rules -- make smoke | jq -r .decision); \
		release_decision=$$(codex execpolicy check --rules .codex/rules/canary.rules -- make release RELEASE_VERSION=v2.3.1 | jq -r .decision); \
		[ "$$read_decision" = allow ] && [ "$$write_decision" = prompt ] && [ "$$human_only_decision" = forbidden ] \
			&& [ "$$commit_gate_decision" = allow ] && [ "$$offline_gate_decision" = allow ] \
			&& [ "$$browser_gate_decision" = prompt ] && [ "$$browser_script_decision" = prompt ] && [ "$$full_gate_decision" = prompt ] \
			&& [ "$$live_gate_decision" = allow ] && [ "$$smoke_decision" = prompt ] \
			&& [ "$$release_decision" = prompt ] || { \
			echo "execpolicy decisions: read=$$read_decision write=$$write_decision human-only=$$human_only_decision commit-gate=$$commit_gate_decision offline-gate=$$offline_gate_decision browser-gate=$$browser_gate_decision browser-script=$$browser_script_decision full-gate=$$full_gate_decision live-gate=$$live_gate_decision smoke=$$smoke_decision release=$$release_decision" >&2; exit 1; \
		}; \
	fi

# Drift gate for the session-start hook's fallback plugin version. When
# CLAUDE_PLUGIN_ROOT is unset the hook compares the binary against this
# hardcoded constant instead of plugin.json, and its skew warning keys on
# major.minor — so major.minor is what must stay in lockstep. The old
# "bump it manually at release time" convention drifted (constant 1.0.3
# vs plugin 1.8.0), hence a gate. Fails closed if the assignment line is
# missing or duplicated, so restructuring the hook can't silently skip it.
hook-version-check: ## Ensure session-start.sh fallback version tracks claude-plugin/.claude-plugin/plugin.json (major.minor)
	@command -v jq >/dev/null 2>&1 || { echo "jq missing on PATH; install jq or skip"; exit 1; }
	@fallback=$$(sed -n 's/^plugin_semver="\([0-9][0-9.]*\)".*/\1/p' claude-plugin/hooks/session-start.sh); \
	count=$$(printf '%s\n' "$$fallback" | grep -c .); \
	if [ "$$count" -ne 1 ]; then \
		echo "hook-version-check: expected exactly one fallback plugin_semver=\"X.Y.Z\" assignment in claude-plugin/hooks/session-start.sh, found $$count" >&2; \
		echo "update the extraction pattern in this target if the hook was restructured" >&2; \
		exit 1; \
	fi; \
	plugin=$$(jq -r '.version // empty' claude-plugin/.claude-plugin/plugin.json); \
	fb_mm=$$(printf '%s' "$$fallback" | awk -F. 'NF>=2 {print $$1 "." $$2}'); \
	plg_mm=$$(printf '%s' "$$plugin" | awk -F. 'NF>=2 {print $$1 "." $$2}'); \
	if [ -z "$$fb_mm" ] || [ -z "$$plg_mm" ]; then \
		echo "hook-version-check: could not parse major.minor (fallback=$$fallback, plugin.json=$$plugin)" >&2; \
		exit 1; \
	fi; \
	if [ "$$fb_mm" != "$$plg_mm" ]; then \
		echo "claude-plugin/hooks/session-start.sh fallback plugin_semver and claude-plugin/.claude-plugin/plugin.json disagree on major.minor:" >&2; \
		echo "  fallback: $$fallback (major.minor $$fb_mm)" >&2; \
		echo "  plugin:   $$plugin (major.minor $$plg_mm)" >&2; \
		echo "bump the constant in claude-plugin/hooks/session-start.sh to match plugin.json" >&2; \
		exit 1; \
	fi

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
modernize-check: ## go fix -diff + modernize gate (Go idiom drift vs go.mod's go version)
	@./scripts/go-tracked-packages_test.sh
	@./scripts/check-go-analysis_test.sh
	@set -e; \
		dir=$$(mktemp -d "$${TMPDIR:-/tmp}/canary-modernize.XXXXXX"); \
		trap 'rm -rf "$$dir"' EXIT HUP INT TERM; \
		pkgs=$$(./scripts/go-tracked-packages.sh ./...) || exit 1; \
		mod_pkgs=$$(printf '%s\n' "$$pkgs" | grep -v '^\./pkg/futu/internal/pb/' || true); \
		tool=$$(go -C tools tool -n modernize) || exit 1; \
		(go fix -diff $$pkgs >"$$dir/fix.out" 2>&1) & pid1=$$!; \
		("$$tool" $$mod_pkgs 2>"$$dir/mod.out" 1>/dev/null) & pid2=$$!; \
		fix_rc=0; wait $$pid1 || fix_rc=$$?; \
		mod_rc=0; wait $$pid2 || mod_rc=$$?; \
		if [ "$$fix_rc" -ne 0 ]; then \
			printf 'go fix failed\n'; cat "$$dir/fix.out"; exit 1; \
		fi >&2; \
		if [ -s "$$dir/fix.out" ]; then \
			echo "go fix found pending changes:"; cat "$$dir/fix.out"; \
			echo "apply with: make modernize"; exit 1; \
		fi; \
		if [ "$$mod_rc" -ne 0 ]; then \
			printf 'modernize failed\n'; cat "$$dir/mod.out"; exit 1; \
		fi >&2; \
		out=$$(grep -v '^go: downloading ' "$$dir/mod.out" || true); \
		if [ -n "$$out" ]; then \
			echo "modernize found pending changes:"; echo "$$out"; \
			echo "apply with: make modernize"; exit 1; \
		fi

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
	go run ./internal/cmd/check-mcp-server-card -write
	cp docs/mcp-server.json docs/.well-known/mcp/server.json

# docs-check is the CI gate: regenerate to a tempfile, diff against the
# checked-in copy, fail if they differ. Catches the "I changed a struct
# tag but forgot to regen" case. Wired into `make check` so it cannot
# be skipped. Uses POSIX tempfiles (not bash process substitution) so
# the recipe runs under /bin/sh on every host.
docs-check: ## Verify checked-in docs/reference/*.md match what the generators emit
	@go test ./internal/cmd/docgen/config-ref ./internal/cmd/docgen/cli-ref ./internal/cmd/docgen/edge-flex ./internal/cmd/docgen/broker-coverage
	@go run ./internal/cmd/check-mcp-server-card
	@cmp -s docs/mcp-server.json docs/.well-known/mcp/server.json || { \
		echo "docs-check: docs/.well-known/mcp/server.json differs from canonical docs/mcp-server.json" >&2; \
		echo "            run \`make docs-regen\` to refresh the public discovery copy" >&2; \
		exit 1; \
	}
	@tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	fail=0; \
	for gen in config-ref mcp-tools cli-ref edge-flex broker-coverage; do \
		case $$gen in \
			config-ref) ref=docs/docs/reference/config.md ;; \
			mcp-tools) ref=docs/docs/reference/mcp-tools.md ;; \
			cli-ref) ref=docs/docs/reference/cli.md ;; \
			edge-flex) ref=docs/docs/reference/edge-flex.md ;; \
			broker-coverage) ref=internal-docs/design/broker-coverage.md ;; \
		esac; \
		go run ./internal/cmd/docgen/$$gen -o "$$tmp/$$gen.md" || exit 1; \
		if ! diff -u "$$ref" "$$tmp/$$gen.md" > /dev/null 2>&1; then \
			echo "docs-check: $$ref out of date; run \`make docs-regen\`"; \
			diff -u "$$ref" "$$tmp/$$gen.md" || true; \
			fail=1; \
		fi; \
	done; \
	go run ./internal/cmd/docgen/config-ref -policy-help -o "$$tmp/policy-help.go" || exit 1; \
	if ! diff -u internal/daemon/policy_help_generated.go "$$tmp/policy-help.go"; then fail=1; fi; \
	exit $$fail

# Markdown is the only prose authority for the generator-declared pages. The
# Pages artifact is built from tracked sources; generated HTML never returns to
# the Git tree. Structural and link checks inspect the exact artifact deployed.
docs-html-check: ## Build and verify the complete Pages artifact
	@go -C tools/docs-html test ./...
	@$(MAKE) docs-translations-check
	@node --test scripts/copy-lint_test.mjs
	@node scripts/render-architecture.mjs --check
	@$(MAKE) pages-build
	@node scripts/copy-lint.mjs --claims-only dist/pages/index.html --skip /reference/ dist/pages

# English is the master of every documentation page. A translation records
# the git blob of the English source it was made from; this lists each one and
# whether the English has moved on since. A translation that is behind renders
# with a notice pointing readers at the English page, so the list informs and
# does not block: a typo fix in English must not wait for a native reader.
# Malformed provenance (a missing source, a bad revision) fails the build.
docs-translations-check: ## List documentation translations and which are behind their English source
	@./scripts/check-translation-revisions.sh
	@go -C tools/docs-html run . -root ../.. -translations

pages-build: ## Build the deployable Pages artifact from tracked sources
	@rm -rf dist/pages
	@mkdir -p dist/pages
	@cp -R docs/. dist/pages/
	@go -C tools/docs-html run . -root ../.. -output-root ../../dist/pages
	@node scripts/check-docs-html-structure.mjs dist/pages
	@node scripts/check-pages-links.mjs dist/pages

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
	@mkdir -p dist/pages/coverage
	@go test -count=1 -coverprofile=dist/pages/coverage/pkg-ibkr.cov ./pkg/ibkr/... >/dev/null
	@go test -count=1 -coverpkg=./pkg/futu -coverprofile=dist/pages/coverage/pkg-futu.cov ./pkg/futu >/dev/null
	@for pkg in ibkr futu; do \
		go tool cover -html=dist/pages/coverage/pkg-$$pkg.cov -o dist/pages/coverage/pkg-$$pkg.html; \
		pct="$$(go tool cover -func=dist/pages/coverage/pkg-$$pkg.cov | awk '/^total:/ {print $$NF}')"; \
		n="$${pct%\%}"; n="$${n%.*}"; \
		color=red; [ "$$n" -ge 60 ] && color=yellow; [ "$$n" -ge 80 ] && color=brightgreen; \
		printf '{"schemaVersion":1,"label":"pkg/%s coverage","message":"%s","color":"%s"}\n' "$$pkg" "$$pct" "$$color" > dist/pages/coverage/pkg-$$pkg.json; \
		echo "pages-coverage: pkg/$$pkg $$pct -> dist/pages/coverage/"; \
	done

# Pull the current S&P-500 membership list from Wikipedia and rewrite
# internal/breadth/spx/members_data.go. Invoked by `make release` so a
# freshly-tagged binary always carries a current list; a release that
# would change the file fails-closed with a "commit and re-run" message
# so the tag and binary stay coherent (see the refresh-spx-members
# block inside `release:` for the dirty-tree guard).
refresh-spx-members: ## Refresh internal/breadth/spx/members_data.go from Wikipedia
	go run ./internal/cmd/refresh-spx-members

# SPY's GICS sector split for the portfolio look-through (#45). Not part of
# `make release`; QQQ and IWM stay hand-maintained in portfolio_sector.go.
refresh-fund-sectors: ## Refresh internal/daemon/fund_sectors_data.go (SPY sector weights) from State Street
	go run ./internal/cmd/refresh-fund-sectors

fmt: ## Apply gofmt -w to every tracked / non-gitignored .go file
	@# Same scope as `make check` so `make fmt && make check` is idempotent.
	git ls-files --cached --others --exclude-standard '*.go' | xargs gofmt -w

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
test-pkg: trading-package-scope-check ## Run pkg/ibkr/... (both build modes) and pkg/futu/... tests under -race, then hold pkg/futu to its 80% coverage floor
	@set -eu; \
		$(LEG) pkg go test -race -timeout=180s ./pkg/ibkr/... & pid1=$$!; \
		$(LEG) pkg-trading go test -race -timeout=180s -tags trading $(TRADING_PKG_TESTS) & pid2=$$!; \
		$(LEG) pkg-futu go test -race -timeout=180s ./pkg/futu/... & pid3=$$!; \
		( \
			prof="$$(mktemp "$${TMPDIR:-/tmp}/pkg-futu-cover.XXXXXX")"; \
			trap 'rm -f "$$prof"' EXIT HUP INT TERM; \
			go test -coverpkg=./pkg/futu -coverprofile="$$prof" ./pkg/futu >/dev/null; \
			pct="$$(go tool cover -func="$$prof" | awk '/^total:/ {print $$NF}')"; \
			n="$${pct%\%}"; n="$${n%.*}"; \
			if [ "$$n" -lt 80 ]; then \
				echo "test-pkg: pkg/futu statement coverage $$pct is below the 80% floor (go test -coverpkg=./pkg/futu ./pkg/futu)" >&2; \
				exit 1; \
			fi; \
			echo "test-pkg: pkg/futu statement coverage $$pct (floor 80%)" \
		) & pid4=$$!; \
		st=0; wait $$pid1 || st=1; wait $$pid2 || st=1; wait $$pid3 || st=1; wait $$pid4 || st=1; exit $$st

# Command entrypoints, the public Go client (the root package and its fake
# daemon in canarytest) and the hermetic registry metadata helper are shipped
# surfaces too. Keep them in one explicit race-enabled leg so both local
# `make test` and CI exercise them without depending on package discovery
# elsewhere in the matrix.
test-support: ## Run command, Go client and CI/release support tests under -race
	$(LEG) support-cmd go test -race -timeout=180s ./cmd/...
	$(LEG) support-client go test -race -timeout=60s ./pkg/canary ./pkg/canarytest/...
	$(LEG) support-scripts go test -race -timeout=60s ./internal/cmd/release-registry-server ./internal/cmd/release-ci-wait ./internal/cmd/release-sign-ed25519 ./internal/cmd/refresh-fund-sectors

# The TWS simulator's scenarios: the real daemon against pkg/ibkr/twssim
# (internal-docs/guides/tws-simulator.md). The daemon's trading leg runs
# only their smoke. The whole tier (about a minute) runs in `make check`
# when the change touches the order path (test-sim-scoped,
# scripts/test-sim-scope.sh) and in the release body before every tag
# (since 2026-12-18; until then it ran only on demand). Hosted CI does not
# run it: a shallow clone has no local main to compare with.
test-sim: ## Run every TWS simulator scenario (real daemon against pkg/ibkr/twssim; about a minute)
	@# One process took 3492.8 s on 2026-11-24; scripts/test-sim.sh runs
	@# TEST_SIM_JOBS copies side by side, each scenario in one of them.
	./scripts/with-gate-lock.sh test-sim $(LEG) sim ./scripts/test-sim.sh

test-sim-scoped: ## Run the simulator tier when the change since local main touches the order path; say so either way
	@if paths=$$(./scripts/test-sim-scope.sh changed); then \
		echo "test-sim-scoped: the order path changed; running make test-sim:"; \
		printf '  %s\n' $$paths; \
		$(MAKE) test-sim; \
	else \
		echo "test-sim-scoped: no order-path file changed since local main; the simulator tier did not run"; \
	fi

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
trading-package-scope-check:
	@set -eu; \
		inputs='{{.ImportPath}} {{.GoFiles}} {{.CgoFiles}} {{.EmbedFiles}} {{.TestGoFiles}} {{.XTestGoFiles}}'; \
		pkgs="$$( { ./scripts/go-tracked-packages.sh ./...; ./scripts/go-tracked-packages.sh -tags trading ./...; } | sort -u)"; \
		differs="$$( { go list -e -f "$$inputs" $$pkgs; go list -e -tags trading -f "$$inputs" $$pkgs; } | sort | uniq -u | cut -d' ' -f1 | sort -u)"; \
		listed="$$(go list $(TRADING_PKG_TESTS) $(TRADING_INTERNAL_TESTS) $(TRADING_DAEMON_TESTS) | sort -u)"; \
		if [ "$$differs" != "$$listed" ]; then \
			echo "trading-package-scope-check: packages whose files differ under -tags trading:" >&2; \
			printf '  %s\n' $$differs >&2; \
			echo "trading test matrix (TRADING_*_TESTS in the Makefile):" >&2; \
			printf '  %s\n' $$listed >&2; \
			echo "make the matrix list exactly the differing packages before proceeding" >&2; \
			exit 1; \
		fi

test-internal: trading-package-scope-check ## Run internal/... under -race excluding the daemon root, tagged packages in both modes
	@set -eu; \
		daemon_pkg="$$(go list ./internal/daemon)"; \
		all_internal="$$(go list ./internal/...)"; \
		internal_pkgs="$$(printf '%s\n' "$$all_internal" | awk -v omit="$$daemon_pkg" '$$0 != omit')"; \
		if [ -n "$$internal_pkgs" ]; then \
			$(LEG) internal go test -race -timeout=240s $$internal_pkgs; \
		fi
	$(LEG) internal-trading go test -race -timeout=240s -tags trading $(TRADING_INTERNAL_TESTS)

# The daemon root's two build modes are separate CI jobs since 2026-08-04:
# together they were the ubuntu test job's 7.5-minute tail, and they share
# nothing but the scope check, so they parallelize cleanly.
#
# Each mode runs sharded: one -race binary, its tests dealt to DAEMON_SHARDS
# processes with private HOME/XDG directories, accepted only when every
# listed test reported once. Within one process the ~1,240 non-parallel
# tests ran one after another and were the whole wall-clock cost.
DAEMON_SHARDS ?= 6
DAEMON_DEFAULT_SHARDS ?= 8
DAEMON_TRADING_SHARDS ?= 4
test-daemon-default: trading-package-scope-check ## Daemon root default build (sharded) + hermetic lifecycle integration
	@set -eu; \
		$(LEG) daemon-default ./scripts/sharded-go-test.sh -shards $(DAEMON_DEFAULT_SHARDS) -timeout 600s ./internal/daemon & pid1=$$!; \
		$(MAKE) test-integration & pid2=$$!; \
		st=0; wait $$pid1 || st=1; wait $$pid2 || st=1; exit $$st

test-daemon-trading: trading-package-scope-check ## Daemon root trading build (write path + trading-sensitive tests, sharded)
	@set -eu; \
		skip="$$(mktemp "$${TMPDIR:-/tmp}/canary-trading-skip.XXXXXX")"; \
		trap 'rm -f "$$skip"' EXIT HUP INT TERM; \
		./scripts/daemon-trading-skip-list.sh internal/daemon >"$$skip"; \
		$(LEG) daemon-trading ./scripts/sharded-go-test.sh -tags trading -skip-file "$$skip" -shards $(DAEMON_TRADING_SHARDS) -timeout 600s $(TRADING_DAEMON_TESTS)

# The three legs are make prerequisites of one sub-make, not three recipe
# lines, so they share the caller's job slots and run side by side. Until
# 2026-10-22 they ran one after another, which put both daemon modes (about
# 17 minutes together) on the critical path of `make test`.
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

# Release builds resolve the commit hash from the *tag*, not from HEAD,
# so the binary's stamped commit matches the git tag a colleague would
# `git checkout`. -buildvcs=false suppresses runtime/debug.BuildInfo's
# vcs.modified flag — the -ldflags vars are authoritative for releases,
# and the dirty/clean signal is only useful for in-tree dev builds.
release-verify: release-smoke ## Compatibility alias for the retained read-only release smoke

release-smoke: smoke-build ## Build a stamped binary and run the retained read-only wire smoke
	@if [ -z "$(RELEASE_VERSION)" ]; then \
		echo "release-smoke: RELEASE_VERSION is required, e.g. make release-smoke RELEASE_VERSION=v0.15.1" >&2; \
		exit 1; \
	fi
	$(MAKE) build VERSION=$(RELEASE_VERSION)
	$(MAKE) smoke-only SMOKE_STRICT=$(SMOKE_STRICT) SPX_EXPECTED_REACHABLE=$(SPX_EXPECTED_REACHABLE)

release-site-check: ## Require osauer.dev/canary static site sync for non-patch releases
	@if [ -z "$(RELEASE_VERSION)" ]; then \
		echo "release-site-check: RELEASE_VERSION is required, e.g. make release-site-check RELEASE_VERSION=v1.8.0" >&2; \
		exit 1; \
	fi
	./scripts/check-release-site-sync.sh $(RELEASE_VERSION)

smoke-build: ## Compile the bin/wire-assert helper used by `make smoke`
	@mkdir -p bin
	go build -o bin/wire-assert ./internal/cmd/wire-assert

smoke-contract-check: ## Keep wire smoke on internal read-only probes after public CLI subtraction
	bash -n scripts/wire-smoke.sh
	@! grep -Eq '\$$BIN"[[:space:]]+(quote|chain|regime|gamma)|run_cli[[:space:]]+[^[:space:]]+[[:space:]]+(quote|chain|regime|gamma)' scripts/wire-smoke.sh || { echo "smoke-contract-check: retired public CLI probe returned" >&2; exit 1; }
	@for call in 'run_probe quote-spy quote --symbol SPY' 'run_probe chain-iv chain --symbol SPY' 'run_probe regime regime' 'run_probe gamma gamma' 'run_probe gamma-spx gamma --scope spx'; do grep -Fq "$$call" scripts/wire-smoke.sh || { echo "smoke-contract-check: missing internal probe: $$call" >&2; exit 1; }; done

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
	@if [ -z "$(RELEASE_VERSION)" ]; then \
		echo "release-binaries: RELEASE_VERSION is required, e.g. make release-binaries RELEASE_VERSION=v0.6.0" >&2; \
		exit 1; \
	fi
	@if ! git rev-parse --verify --quiet "refs/tags/$(RELEASE_VERSION)^{commit}" >/dev/null; then \
		echo "release-binaries: tag $(RELEASE_VERSION) does not exist; run \`make release RELEASE_VERSION=$(RELEASE_VERSION)\` first" >&2; \
		exit 1; \
	fi
	./scripts/with-release-tag-checkout.sh "$(RELEASE_VERSION)" \
		"$(CURDIR)/scripts/build-release-artifacts.sh" all "$(RELEASE_VERSION)" "$(abspath $(DIST_DIR))" \
		"$(RELEASE_TARGETS)" "$(RELEASE_BUILD_JOBS)" "$(STRIP_LDFLAGS)"
	@echo
	@echo "Built artefacts in $(DIST_DIR)/:"
	@ls -la $(DIST_DIR)

release-mcpb: ## Build the cross-platform MCP Bundle from release tarballs
	@if [ -z "$(RELEASE_VERSION)" ]; then \
		echo "release-mcpb: RELEASE_VERSION is required, e.g. make release-mcpb RELEASE_VERSION=v1.2.1" >&2; \
		exit 1; \
	fi
	./scripts/with-release-tag-checkout.sh "$(RELEASE_VERSION)" \
		"$(CURDIR)/scripts/build-release-artifacts.sh" mcpb "$(RELEASE_VERSION)" "$(abspath $(DIST_DIR))" \
		"$(RELEASE_TARGETS)" "$(RELEASE_BUILD_JOBS)" "$(STRIP_LDFLAGS)"

release-checksums: ## Sign SHA256SUMS for tarballs and MCPB assets
	@if [ -z "$(RELEASE_VERSION)" ]; then \
		echo "release-checksums: RELEASE_VERSION is required, e.g. make release-checksums RELEASE_VERSION=v1.2.1" >&2; \
		exit 1; \
	fi
	./scripts/with-release-tag-checkout.sh "$(RELEASE_VERSION)" \
		"$(CURDIR)/scripts/build-release-artifacts.sh" checksums "$(RELEASE_VERSION)" "$(abspath $(DIST_DIR))" \
		"$(RELEASE_TARGETS)" "$(RELEASE_BUILD_JOBS)" "$(STRIP_LDFLAGS)"

# The published payload set is fixed by the release contract — four targets
# x read-only/trading tarballs plus the versioned and floating MCPB — and is
# never a function of what matrix the caller asked for. Counting assets is not
# enough: six correct files plus four duplicates also counts to ten, so the
# gate compares exact names. Both the pre-tag proof in _release-run and the
# pre-publication proof in _release-publish run this one authority.
release-payload-inventory-check:
	@./scripts/check-release-payload-inventory.sh "$(RELEASE_VERSION)" "$(abspath $(DIST_DIR))"

release-registry-server: ## Generate and validate dist/server.json for MCP Registry publishing
	@if [ -z "$(RELEASE_VERSION)" ]; then \
		echo "release-registry-server: RELEASE_VERSION is required, e.g. make release-registry-server RELEASE_VERSION=v1.2.1" >&2; \
		exit 1; \
	fi
	@if [ ! -f "$(DIST_DIR)/canary-$(RELEASE_VERSION).mcpb" ]; then \
		echo "release-registry-server: missing $(DIST_DIR)/canary-$(RELEASE_VERSION).mcpb; run make release-mcpb" >&2; \
		exit 1; \
	fi
	@set -eu; \
	template=$$(mktemp "$${TMPDIR:-/tmp}/canary-registry-template.XXXXXX") || exit 1; \
	trap 'rm -f "$$template"' EXIT HUP INT TERM; \
	python3 ./scripts/materialize-release-tag-file.py \
		"$(RELEASE_VERSION)" server.json "$$template"; \
	go run ./internal/cmd/release-registry-server "$(RELEASE_VERSION)" "$$template" \
		"$(DIST_DIR)/canary-$(RELEASE_VERSION).mcpb" "$(DIST_DIR)/server.json"; \
	./scripts/retry-transport.sh $(MCP_PUBLISHER) validate "$(DIST_DIR)/server.json"

registry-login: ## Refresh MCP Registry auth token (default: GitHub device flow)
	$(MCP_PUBLISHER) login $(MCP_REGISTRY_LOGIN_METHOD)

homebrew-tap-update: ## Update osauer/homebrew-tap Formula/canary.rb from a published release's SHA256SUMS
	@if [ -z "$(RELEASE_VERSION)" ]; then \
		echo "homebrew-tap-update: RELEASE_VERSION is required, e.g. make homebrew-tap-update RELEASE_VERSION=v3.53.3" >&2; \
		exit 1; \
	fi
	./scripts/update-homebrew-tap.sh "$(RELEASE_VERSION)"

release-auth-preflight: ## Fail-fast signing key + gh auth + registry fallback preconditions
	@go run ./internal/cmd/release-sign-ed25519 \
		-public internal/update/release-signing-key.ed25519.pem -check-key
	MCP_REGISTRY_AUTO_LOGIN=$(MCP_REGISTRY_AUTO_LOGIN) \
		./scripts/release-auth-preflight.sh "$(MCP_PUBLISHER)" "$(MCP_REGISTRY_LOGIN_METHOD)"

release-origin-check:
	@./scripts/check-release-origin.sh

release-ci-wait: ## Require exact-HEAD success from every source-controlled push-to-main workflow
	$(MAKE) release-origin-check
	@command -v gh >/dev/null 2>&1 || { echo "release-ci-wait: gh CLI not on PATH" >&2; exit 1; }
	@GOFLAGS= go run ./internal/cmd/release-ci-wait \
		-contract scripts/release-ci-contract.json \
		-sha "$$(git rev-parse HEAD)" -branch "$(MAIN_BRANCH)" -event push \
		-poll "$(RELEASE_CI_POLL)" -timeout "$(RELEASE_CI_TIMEOUT)"

_release-ci-wait-historical:
	$(if $(filter default,$(origin MAKE)),,$(error _release-ci-wait-historical: MAKE must not be overridden))
	$(if $(filter file,$(origin MAKEFLAGS)),,$(error _release-ci-wait-historical: MAKEFLAGS must not be overridden))
	$(if $(release_unsafe_makeflags),$(error _release-ci-wait-historical: unsafe Make flags are forbidden),)
	$(if $(filter file,$(origin MAKEFILE_LIST)),,$(error _release-ci-wait-historical: MAKEFILE_LIST must not be overridden))
	$(if $(strip $(MAKEFILES)),$(error _release-ci-wait-historical: MAKEFILES must be empty),)
	$(if $(filter 1,$(words $(MAKEFILE_LIST))),,$(error _release-ci-wait-historical: exactly one makefile is required))
	$(if $(filter Makefile,$(MAKEFILE_LIST)),,$(error _release-ci-wait-historical: only the canonical Makefile is allowed))
	$(if $(release_overridden_vars),$(error _release-ci-wait-historical: release variables must not be overridden: $(release_overridden_vars)),)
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
	contract=$$(mktemp "$${TMPDIR:-/tmp}/canary-release-ci-contract.XXXXXX") || exit 1; \
	trap 'rm -f "$$contract"' EXIT HUP INT TERM; \
	python3 ./scripts/materialize-release-ci-contract.py \
		"$(RELEASE_VERSION)" "$$contract"; \
	GOFLAGS= go run ./internal/cmd/release-ci-wait \
		-contract "$$contract" -historical \
		-sha "$$release_sha" -branch "$(MAIN_BRANCH)" -event push \
		-poll "$(RELEASE_CI_POLL)" -timeout "$(RELEASE_CI_TIMEOUT)"

# Keep the mutable main-ref assertion separate from exact-SHA Actions evidence:
# release-resume must verify the tagged SHA even after its owning branch advances.
release-main-candidate-check:
	$(MAKE) release-origin-check
	@sha=$$(git rev-parse HEAD) || exit 1; \
	remote_line=$$(git ls-remote --exit-code --refs origin "refs/heads/$(MAIN_BRANCH)") || { \
		echo "release-main-candidate-check: cannot resolve origin/$(MAIN_BRANCH)" >&2; \
		exit 1; \
	}; \
	set -- $$remote_line; \
	if [ "$$#" -ne 2 ] || [ "$$2" != "refs/heads/$(MAIN_BRANCH)" ]; then \
		echo "release-main-candidate-check: malformed origin/$(MAIN_BRANCH) response" >&2; \
		exit 1; \
	fi; \
	if [ "$$1" != "$$sha" ]; then \
		echo "release-main-candidate-check: origin/$(MAIN_BRANCH) is $$1, expected release candidate $$sha" >&2; \
		exit 1; \
	fi

release-source-candidate-check:
	@./scripts/check-release-source.sh --mode tag "$(RELEASE_VERSION)"

release-controller-source-check:
	$(MAKE) release-origin-check
	@./scripts/check-release-source.sh --mode controller "$(RELEASE_VERSION)"

# The registry workflow checks out github.workflow_sha, which is the tag commit
# on a release publication and the dispatch ref head on a manual heal. Its
# anchor therefore follows the trigger, and only this target takes it from the
# caller; every other source proof names one fixed mode.
release-source-mode-check:
	$(MAKE) release-origin-check
	@./scripts/check-release-source.sh --mode "$(RELEASE_SOURCE_MODE)" "$(RELEASE_VERSION)"

release-tag-candidate-check:
	$(MAKE) release-origin-check
	@./scripts/check-release-tag.sh "$(RELEASE_VERSION)"

release-plugin-tag-candidate-check:
	$(MAKE) release-origin-check
	@./scripts/check-release-tag.sh --plugin "$(RELEASE_VERSION)"

release-github-candidate-check:
	$(MAKE) release-origin-check
	$(MAKE) release-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	@./scripts/check-github-release.sh "$(RELEASE_VERSION)" "$(DIST_DIR)"

release-github-assets: ## Hydrate and verify the exact signed asset set from an existing GitHub release
	@if ! echo "$(RELEASE_VERSION)" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$$'; then \
		echo "release-github-assets: RELEASE_VERSION must look like vX.Y.Z (got $(RELEASE_VERSION))" >&2; \
		exit 1; \
	fi
	$(MAKE) release-source-mode-check RELEASE_VERSION=$(RELEASE_VERSION)
	@./scripts/hydrate-github-release-assets.sh "$(RELEASE_VERSION)" "$(abspath $(DIST_DIR))"
	$(MAKE) release-github-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)

registry-publish: ## Recover registry publication from an exact tagged release worktree
	$(if $(filter default,$(origin MAKE)),,$(error registry-publish: MAKE must not be overridden))
	$(if $(filter file,$(origin MAKEFLAGS)),,$(error registry-publish: MAKEFLAGS must not be overridden))
	$(if $(release_unsafe_makeflags),$(error registry-publish: unsafe Make flags are forbidden),)
	$(if $(filter file,$(origin MAKEFILE_LIST)),,$(error registry-publish: MAKEFILE_LIST must not be overridden))
	$(if $(strip $(MAKEFILES)),$(error registry-publish: MAKEFILES must be empty),)
	$(if $(filter 1,$(words $(MAKEFILE_LIST))),,$(error registry-publish: exactly one makefile is required))
	$(if $(filter Makefile,$(MAKEFILE_LIST)),,$(error registry-publish: only the canonical Makefile is allowed))
	$(if $(release_overridden_vars),$(error registry-publish: release variables must not be overridden: $(release_overridden_vars)),)
	@if ! echo "$(RELEASE_VERSION)" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$$'; then \
		echo "registry-publish: RELEASE_VERSION must look like vX.Y.Z (got $(RELEASE_VERSION))" >&2; \
		exit 1; \
	fi
	$(MAKE) release-controller-source-check RELEASE_VERSION=$(RELEASE_VERSION)
	@./scripts/check-release-ci-contract.sh
	$(MAKE) release-origin-check
	$(MAKE) release-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-plugin-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-github-assets RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) _release-ci-wait-historical RELEASE_PIPELINE_ENTRY=release-resume RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-registry-server RELEASE_VERSION=$(RELEASE_VERSION)
	MCP_REGISTRY_AUTO_LOGIN=$(MCP_REGISTRY_AUTO_LOGIN) MCP_REGISTRY_LOGIN_METHOD=$(MCP_REGISTRY_LOGIN_METHOD) \
		./scripts/registry-publish-with-login.sh "$(MCP_PUBLISHER)" "$(DIST_DIR)/server.json"

registry-publish-verify-first: ## Release-only: wait for Actions OIDC, then fall back to direct login + publish
	$(if $(filter default,$(origin MAKE)),,$(error registry-publish-verify-first: MAKE must not be overridden))
	$(if $(filter file,$(origin MAKEFLAGS)),,$(error registry-publish-verify-first: MAKEFLAGS must not be overridden))
	$(if $(release_unsafe_makeflags),$(error registry-publish-verify-first: unsafe Make flags are forbidden),)
	$(if $(filter file,$(origin MAKEFILE_LIST)),,$(error registry-publish-verify-first: MAKEFILE_LIST must not be overridden))
	$(if $(strip $(MAKEFILES)),$(error registry-publish-verify-first: MAKEFILES must be empty),)
	$(if $(filter 1,$(words $(MAKEFILE_LIST))),,$(error registry-publish-verify-first: exactly one makefile is required))
	$(if $(filter Makefile,$(MAKEFILE_LIST)),,$(error registry-publish-verify-first: only the canonical Makefile is allowed))
	$(if $(release_overridden_vars),$(error registry-publish-verify-first: release variables must not be overridden: $(release_overridden_vars)),)
	@if ! echo "$(RELEASE_VERSION)" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$$'; then \
		echo "registry-publish-verify-first: RELEASE_VERSION must look like vX.Y.Z (got $(RELEASE_VERSION))" >&2; \
		exit 1; \
	fi
	$(MAKE) release-controller-source-check RELEASE_VERSION=$(RELEASE_VERSION)
	@./scripts/check-release-ci-contract.sh
	$(MAKE) release-origin-check
	$(MAKE) release-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-plugin-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	@# Primary path (entry=release): dist/ holds the set this pipeline just
	@# built, checksummed, signed, and uploaded; release-github-candidate-check
	@# proves GitHub's asset inventory, per-asset sha256 digests, signed
	@# SHA256SUMS bytes, and release body all equal that local set, so byte
	@# re-hydration of ~130MB adds no evidence and ~3 min (operator decision
	@# 2026-08-03). Resume/recovery entries keep full hydration because their
	@# local dist/ cannot be trusted to match the published release.
	$(if $(filter release,$(RELEASE_PIPELINE_ENTRY)),$(MAKE) release-github-candidate-check RELEASE_VERSION=$(RELEASE_VERSION),$(MAKE) release-github-assets RELEASE_VERSION=$(RELEASE_VERSION))
	$(MAKE) _release-ci-wait-historical RELEASE_PIPELINE_ENTRY=release-resume RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-registry-server RELEASE_VERSION=$(RELEASE_VERSION)
	@./scripts/registry-publish-verify-first.sh "$(RELEASE_VERSION)" \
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
# verified in place, and only then flipped to published+latest (2026-08-04):
# the publication event — and the registry OIDC workflow it triggers — never
# sees a partial upload, which is also what makes the parallel upload safe.
# Stale drafts from an interrupted attempt are pruned first; published
# releases are never touched by the prune.
_release-publish:
	$(if $(filter default,$(origin MAKE)),,$(error _release-publish: MAKE must not be overridden))
	$(if $(filter file,$(origin MAKEFLAGS)),,$(error _release-publish: MAKEFLAGS must not be overridden))
	$(if $(release_unsafe_makeflags),$(error _release-publish: unsafe Make flags are forbidden),)
	$(if $(filter file,$(origin MAKEFILE_LIST)),,$(error _release-publish: MAKEFILE_LIST must not be overridden))
	$(if $(strip $(MAKEFILES)),$(error _release-publish: MAKEFILES must be empty),)
	$(if $(filter 1,$(words $(MAKEFILE_LIST))),,$(error _release-publish: exactly one makefile is required))
	$(if $(filter Makefile,$(MAKEFILE_LIST)),,$(error _release-publish: only the canonical Makefile is allowed))
	$(if $(release_overridden_vars),$(error _release-publish: release variables must not be overridden: $(release_overridden_vars)),)
	@if [ "$(MAKELEVEL)" -lt 1 ]; then \
		echo "_release-publish: internal pipeline helper; invoke 'make release RELEASE_VERSION=vX.Y.Z'" >&2; \
		exit 1; \
	fi
	@case "$(RELEASE_PIPELINE_ENTRY)" in \
		release|release-resume) ;; \
		*) echo "_release-publish: invalid internal pipeline entry" >&2; exit 1 ;; \
	esac
	@if ! echo "$(RELEASE_VERSION)" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$$'; then \
		echo "_release-publish: RELEASE_VERSION must look like vX.Y.Z (got $(RELEASE_VERSION))" >&2; \
		exit 1; \
	fi
	$(if $(filter release,$(RELEASE_PIPELINE_ENTRY)),$(MAKE) release-ci-wait,$(MAKE) _release-ci-wait-historical RELEASE_PIPELINE_ENTRY=release-resume)
	$(MAKE) release-payload-inventory-check RELEASE_VERSION=$(RELEASE_VERSION)
	@cd "$(DIST_DIR)" && shasum -a 256 -c SHA256SUMS
	@command -v gh >/dev/null 2>&1 || { echo "_release-publish: gh CLI not on PATH; brew install gh" >&2; exit 1; }
	$(if $(filter release,$(RELEASE_PIPELINE_ENTRY)),$(MAKE) changelog-lint RELEASE_VERSION=$(RELEASE_VERSION),$(MAKE) changelog-lint-historical RELEASE_VERSION=$(RELEASE_VERSION) RELEASE_SOURCE_DIR="$(RELEASE_SOURCE_DIR)")
	@notes=$$(mktemp -t canary-release-notes.XXXXXX) && \
	changelog=$$(mktemp -t canary-release-changelog.XXXXXX) && \
	template=$$(mktemp -t canary-release-notes-template.XXXXXX) && \
	trap 'rm -f $$notes $$changelog $$template' EXIT && \
	python3 ./scripts/materialize-release-tag-file.py \
		"$(RELEASE_VERSION)" CHANGELOG.md "$$changelog" && \
	python3 ./scripts/materialize-release-tag-file.py \
		"$(RELEASE_VERSION)" .github/release-notes-template.md "$$template" && \
	./scripts/render-release-notes.sh "$(RELEASE_VERSION)" "$$changelog" "$$template" "$$notes" && \
	assets=""; asset_count=0; \
	while read -r digest asset; do \
		case "$$asset" in ""|*/*|*[!A-Za-z0-9._-]*) echo "_release-publish: unsafe SHA256SUMS asset name: $$asset" >&2; exit 1 ;; esac; \
		[ -n "$$digest" ] && [ -f "$(DIST_DIR)/$$asset" ] || { echo "_release-publish: missing checksummed asset $$asset" >&2; exit 1; }; \
		assets="$$assets $(DIST_DIR)/$$asset"; asset_count=$$((asset_count + 1)); \
	done < "$(DIST_DIR)/SHA256SUMS"; \
	[ "$$asset_count" -eq 10 ] || { echo "_release-publish: expected 10 checksummed payloads, got $$asset_count" >&2; exit 1; }; \
	title="$${MESSAGE:-$(RELEASE_VERSION)}" && \
	./scripts/prune-github-release-drafts.sh "$(RELEASE_VERSION)" && \
	./scripts/check-release-origin.sh && \
	./scripts/check-release-tag.sh "$(RELEASE_VERSION)" && \
	gh release create $(RELEASE_VERSION) --repo github.com/osauer/canary --verify-tag --draft --notes-file $$notes --title "$$title" && \
	./scripts/upload-release-assets.sh "$(RELEASE_VERSION)" $$assets $(DIST_DIR)/SHA256SUMS $(DIST_DIR)/SHA256SUMS.asc $(DIST_DIR)/SHA256SUMS.ed25519 && \
	CHECK_GITHUB_RELEASE_STAGE=draft ./scripts/check-github-release.sh "$(RELEASE_VERSION)" "$(DIST_DIR)" && \
	gh release edit $(RELEASE_VERSION) --repo github.com/osauer/canary --draft=false --latest

changelog-check: ## Verify CHANGELOG.md has no template or maintainer-process leakage
	@./scripts/check-changelog-public.sh

# Born of the 2026-06-11 incident: a root-level scratch page with real
# margin/net-liq figures shipped in the v1.9.0 tag and needed a history
# rewrite. Fails on root HTML, *lab*.html / *scratch* names, and IBKR
# account IDs (U/DU + 6-9 digits) in every tracked file, including tests
# and binary blobs, and on current holdings and the live book's net
# liquidation value and cash balances named in tracked text (the money
# check born of the 2026-10-05 leaks); those denylists are read from the
# running daemon (internal/cmd/account-data), never from daemon.db itself, so CI
# and contributor machines skip them.
account-data-check: ## No IBKR account data, holdings, money figures, or scratch pages in tracked files
	@./scripts/check-no-account-data.sh
	@./scripts/check-no-account-data_test.sh

changelog-lint: ## Validate the topmost CHANGELOG.md entry matches RELEASE_VERSION and has required shape
	@if [ -z "$(RELEASE_VERSION)" ]; then \
		echo "changelog-lint: RELEASE_VERSION is required, e.g. make changelog-lint RELEASE_VERSION=v0.27.12" >&2; \
		exit 1; \
	fi
	@RELEASE_VERSION=$(RELEASE_VERSION) \
		CHANGELOG_PATH=CHANGELOG.md \
		CHANGELOG_HISTORICAL=0 \
		./scripts/check-changelog-entry.sh
	@# Local only: reads git and the changelog, never GitHub. Kept out of
	@# changelog-lint-historical, whose immutable source has no release range.
	@RELEASE_VERSION=$(RELEASE_VERSION) \
		CHANGELOG_PATH=CHANGELOG.md \
		./scripts/check-changelog-issue-refs.sh
	@./scripts/check-changelog-issue-refs_test.sh

changelog-lint-historical:
	@if [ -z "$(RELEASE_VERSION)" ] || [ -z "$(RELEASE_SOURCE_DIR)" ]; then \
		echo "changelog-lint-historical: release version and immutable source are required" >&2; \
		exit 1; \
	fi
	@RELEASE_VERSION=$(RELEASE_VERSION) \
		CHANGELOG_PATH="$(RELEASE_SOURCE_DIR)/CHANGELOG.md" \
		CHANGELOG_HISTORICAL=1 \
		./scripts/check-changelog-entry.sh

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
# Sequence: cheap local/plugin gates → candidate push (starts the exact full
# Actions matrix) → read-only paper preview → stamped build → live/paper
# smoke → exact-SHA Actions wait → recoverable local tag/artifact assembly →
# final Actions/main recheck → atomic tag publish. The early preview exercises
# the account-currency, FX, and broker WhatIf path before the expensive local
# smoke; the transmitting smoke and CI authority both stay before tagging.
# The pipeline body (_release-run) executes in a detached worktree checked out
# at the operator's committed HEAD, so this checkout stays free for concurrent
# work and local edits can never leak into release artifacts. It
# fast-forward-pushes that candidate to origin/MAIN_BRANCH once its local
# checks have passed.
release: ## Cut a release from an isolated worktree of committed HEAD: make release RELEASE_VERSION=vX.Y.Z [MESSAGE="..."]
	$(if $(filter default,$(origin MAKE)),,$(error release: MAKE must not be overridden))
	$(if $(filter file,$(origin MAKEFLAGS)),,$(error release: MAKEFLAGS must not be overridden))
	$(if $(release_unsafe_makeflags),$(error release: unsafe Make flags are forbidden),)
	$(if $(filter file,$(origin MAKEFILE_LIST)),,$(error release: MAKEFILE_LIST must not be overridden))
	$(if $(strip $(MAKEFILES)),$(error release: MAKEFILES must be empty),)
	$(if $(filter 1,$(words $(MAKEFILE_LIST))),,$(error release: exactly one makefile is required))
	$(if $(filter Makefile,$(MAKEFILE_LIST)),,$(error release: only the canonical Makefile is allowed))
	$(if $(release_overridden_vars),$(error release: release variables must not be overridden: $(release_overridden_vars)),)
	@if [ -z "$(RELEASE_VERSION)" ]; then \
		echo "release: RELEASE_VERSION is required, e.g. make release RELEASE_VERSION=v0.3.1" >&2; \
		exit 1; \
	fi
	@if ! echo "$(RELEASE_VERSION)" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$$'; then \
		echo "release: RELEASE_VERSION must look like vX.Y.Z (got $(RELEASE_VERSION))" >&2; \
		exit 1; \
	fi
	@./scripts/check-release-major.sh "$(RELEASE_VERSION)"
	@branch=$$(git symbolic-ref --quiet --short HEAD) || { echo "release: checkout must be on $(MAIN_BRANCH)" >&2; exit 1; }; \
	if [ "$$branch" != "$(MAIN_BRANCH)" ]; then \
		echo "release: $(RELEASE_VERSION) belongs to $(MAIN_BRANCH), not $$branch" >&2; \
		exit 1; \
	fi
	$(MAKE) release-origin-check
	@# Fetch so origin/MAIN_BRANCH means GitHub's state, not a stale local
	@# remote-tracking ref. Releasing needs the network anyway.
	@git fetch origin $(MAIN_BRANCH) --quiet || { \
		echo "release: git fetch origin $(MAIN_BRANCH) failed; releasing requires the network" >&2; \
		exit 1; \
	}
	@# The release ships exactly the operator's committed HEAD. If origin has
	@# commits this checkout lacks, releasing HEAD would drop landed work from
	@# the release — that is a merge decision for a human, so refuse.
	@git merge-base --is-ancestor origin/$(MAIN_BRANCH) HEAD || { \
		echo "release: origin/$(MAIN_BRANCH) has commits this checkout lacks; pull/rebase first:" >&2; \
		git log --oneline HEAD..origin/$(MAIN_BRANCH) >&2; \
		exit 1; \
	}
	@if git rev-parse --verify --quiet $(RELEASE_VERSION) >/dev/null; then \
		echo "release: tag $(RELEASE_VERSION) already exists locally" >&2; \
		exit 1; \
	fi
	@if git ls-remote --tags --exit-code origin $(RELEASE_VERSION) >/dev/null 2>&1; then \
		echo "release: tag $(RELEASE_VERSION) already exists on origin" >&2; \
		exit 1; \
	fi
	@# Nothing is pushed from this checkout. _release-run pushes the candidate
	@# from the worktree, after the local checks that need no network have
	@# passed on exactly that commit. Until 2026-12-17 the push came first,
	@# to start hosted CI a minute sooner; a failed stamp, changelog or
	@# spine check then left an unproven commit on the public branch.
	@wt="$(RELEASE_WORKTREE_ROOT)/canary-release-$(RELEASE_VERSION)"; \
	sha=$$(git rev-parse HEAD); \
	if [ -e "$$wt" ]; then \
		echo "release: $$wt already exists (previous failed run?)." >&2; \
		echo "        inspect it, then remove with: git worktree remove --force $$wt" >&2; \
		exit 1; \
	fi; \
	echo "==> release worktree: $$wt (HEAD @ $$sha)"; \
	git worktree add --detach "$$wt" "$$sha" || exit 1; \
	msg="$${MESSAGE:-$(RELEASE_VERSION)}"; \
	if MESSAGE="$$msg" $(MAKE) -C "$$wt" _release-run RELEASE_PIPELINE_ENTRY=release RELEASE_VERSION=$(RELEASE_VERSION) $(if $(wildcard bin/mcp-publisher),MCP_PUBLISHER=$(CURDIR)/bin/mcp-publisher); then \
		git worktree remove --force "$$wt"; \
	else \
		echo "release: pipeline failed; worktree kept for inspection: $$wt" >&2; \
		echo "        when done: git worktree remove --force $$wt" >&2; \
		exit 1; \
	fi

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
	$(if $(filter default,$(origin MAKE)),,$(error release-resume: MAKE must not be overridden))
	$(if $(filter file,$(origin MAKEFLAGS)),,$(error release-resume: MAKEFLAGS must not be overridden))
	$(if $(release_unsafe_makeflags),$(error release-resume: unsafe Make flags are forbidden),)
	$(if $(filter file,$(origin MAKEFILE_LIST)),,$(error release-resume: MAKEFILE_LIST must not be overridden))
	$(if $(strip $(MAKEFILES)),$(error release-resume: MAKEFILES must be empty),)
	$(if $(filter 1,$(words $(MAKEFILE_LIST))),,$(error release-resume: exactly one makefile is required))
	$(if $(filter Makefile,$(MAKEFILE_LIST)),,$(error release-resume: only the canonical Makefile is allowed))
	$(if $(release_overridden_vars),$(error release-resume: release variables must not be overridden: $(release_overridden_vars)),)
	@if [ -z "$(RELEASE_VERSION)" ]; then \
		echo "release-resume: RELEASE_VERSION is required, e.g. make release-resume RELEASE_VERSION=v0.3.1" >&2; \
		exit 1; \
	fi
	@if ! echo "$(RELEASE_VERSION)" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$$'; then \
		echo "release-resume: RELEASE_VERSION must look like vX.Y.Z (got $(RELEASE_VERSION))" >&2; \
		exit 1; \
	fi
	@./scripts/check-release-major.sh "$(RELEASE_VERSION)"
	@branch=$$(git symbolic-ref --quiet --short HEAD) || { echo "release-resume: checkout must be on $(MAIN_BRANCH)" >&2; exit 1; }; \
	if [ "$$branch" != "$(MAIN_BRANCH)" ]; then \
		echo "release-resume: $(RELEASE_VERSION) belongs to $(MAIN_BRANCH), not $$branch" >&2; \
		exit 1; \
	fi
	$(MAKE) release-origin-check
	@git fetch origin --tags --quiet || { \
		echo "release-resume: git fetch origin failed; resuming requires the network" >&2; \
		exit 1; \
	}
	@release_sha=$$(git rev-parse --verify --quiet "refs/tags/$(RELEASE_VERSION)^{commit}") || { \
		echo "release-resume: tag $(RELEASE_VERSION) does not exist locally; nothing to resume — run make release" >&2; \
		exit 1; \
	}; \
	peeled=$$(git ls-remote origin "refs/tags/$(RELEASE_VERSION)^{}" | awk '{print $$1}'); \
	plain=$$(git ls-remote origin "refs/tags/$(RELEASE_VERSION)" | awk '{print $$1}'); \
	remote_commit=$${peeled:-$$plain}; \
	if [ -z "$$remote_commit" ]; then \
		echo "release-resume: tag $(RELEASE_VERSION) is not on origin; the failure predates the irreversible boundary." >&2; \
		echo "        delete the local tag (git tag -d $(RELEASE_VERSION)) and re-run make release" >&2; \
		exit 1; \
	fi; \
	if [ "$$remote_commit" != "$$release_sha" ]; then \
		echo "release-resume: origin tag $(RELEASE_VERSION) points at $$remote_commit but the local tag at $$release_sha; refusing to resume a diverged tag" >&2; \
		exit 1; \
	fi; \
	controller_sha=$$(git rev-parse --verify "HEAD^{commit}") || exit 1; \
	if ! git cat-file blob "$$controller_sha:Makefile" | grep -Fqx 'RELEASE_CONTROLLER_CONTRACT = release-controller-v1'; then \
		echo "release-resume: committed HEAD lacks the current recovery-controller contract; update and commit $(MAIN_BRANCH) first" >&2; \
		exit 1; \
	fi; \
	controller_wt="$(RELEASE_WORKTREE_ROOT)/canary-resume-$(RELEASE_VERSION)-controller"; \
	source_wt="$(RELEASE_WORKTREE_ROOT)/canary-resume-$(RELEASE_VERSION)-source"; \
	for wt in "$$controller_wt" "$$source_wt"; do \
		if [ -e "$$wt" ]; then \
			echo "release-resume: $$wt already exists (previous failed resume?)." >&2; \
			echo "        inspect it, then remove with: git worktree remove --force $$wt" >&2; \
			exit 1; \
		fi; \
	done; \
	echo "==> resume controller: $$controller_wt (controller @ $$controller_sha)"; \
	git worktree add --detach "$$controller_wt" "$$controller_sha" || exit 1; \
	echo "==> immutable release source: $$source_wt (tag $(RELEASE_VERSION) @ $$release_sha)"; \
	if ! git worktree add --detach "$$source_wt" "$$release_sha"; then \
		git worktree remove --force "$$controller_wt" >/dev/null 2>&1 || true; \
		exit 1; \
	fi; \
	msg="$${MESSAGE:-$(RELEASE_VERSION)}"; \
	if MESSAGE="$$msg" $(MAKE) -C "$$controller_wt" _release-resume-run RELEASE_PIPELINE_ENTRY=release-resume RELEASE_VERSION=$(RELEASE_VERSION) RELEASE_SOURCE_DIR="$$source_wt" $(if $(wildcard bin/mcp-publisher),MCP_PUBLISHER=$(CURDIR)/bin/mcp-publisher); then \
		git worktree remove --force "$$source_wt" || exit 1; \
		git worktree remove --force "$$controller_wt"; \
	else \
		echo "release-resume: resume failed; worktrees kept for inspection:" >&2; \
		echo "        controller: $$controller_wt" >&2; \
		echo "        source:     $$source_wt" >&2; \
		echo "        when done, remove each with: git worktree remove --force <path>" >&2; \
		exit 1; \
	fi

_release-resume-run:
	$(if $(filter default,$(origin MAKE)),,$(error _release-resume-run: MAKE must not be overridden))
	$(if $(filter file,$(origin MAKEFLAGS)),,$(error _release-resume-run: MAKEFLAGS must not be overridden))
	$(if $(release_unsafe_makeflags),$(error _release-resume-run: unsafe Make flags are forbidden),)
	$(if $(filter file,$(origin MAKEFILE_LIST)),,$(error _release-resume-run: MAKEFILE_LIST must not be overridden))
	$(if $(strip $(MAKEFILES)),$(error _release-resume-run: MAKEFILES must be empty),)
	$(if $(filter 1,$(words $(MAKEFILE_LIST))),,$(error _release-resume-run: exactly one makefile is required))
	$(if $(filter Makefile,$(MAKEFILE_LIST)),,$(error _release-resume-run: only the canonical Makefile is allowed))
	$(if $(release_overridden_vars),$(error _release-resume-run: release variables must not be overridden: $(release_overridden_vars)),)
	@if [ "$(MAKELEVEL)" -lt 1 ] || [ "$(RELEASE_PIPELINE_ENTRY)" != "release-resume" ]; then \
		echo "_release-resume-run: internal pipeline body; invoke 'make release-resume RELEASE_VERSION=vX.Y.Z'" >&2; \
		exit 1; \
	fi
	@if ! echo "$(RELEASE_VERSION)" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$$'; then \
		echo "_release-resume-run: RELEASE_VERSION must look like vX.Y.Z (got $(RELEASE_VERSION))" >&2; \
		exit 1; \
	fi
	@if [ -z "$(RELEASE_SOURCE_DIR)" ] || [ ! -d "$(RELEASE_SOURCE_DIR)" ] || [ -L "$(RELEASE_SOURCE_DIR)" ]; then \
		echo "_release-resume-run: RELEASE_SOURCE_DIR must be the immutable tag worktree" >&2; \
		exit 1; \
	fi
	@source_root=$$(git -C "$(RELEASE_SOURCE_DIR)" rev-parse --show-toplevel) || exit 1; \
	source_root=$$(cd "$$source_root" && pwd -P) || exit 1; \
	source_dir=$$(cd "$(RELEASE_SOURCE_DIR)" && pwd -P) || exit 1; \
	release_sha=$$(git rev-parse --verify "refs/tags/$(RELEASE_VERSION)^{commit}") || exit 1; \
	source_sha=$$(git -C "$$source_dir" rev-parse --verify "HEAD^{commit}") || exit 1; \
	if [ "$$source_root" != "$$source_dir" ] || [ "$$source_sha" != "$$release_sha" ] \
		|| [ -n "$$(git -C "$$source_dir" status --porcelain --untracked-files=normal)" ]; then \
		echo "_release-resume-run: release source is not the clean exact tag worktree" >&2; \
		exit 1; \
	fi
	@if [ ! -f "$(RELEASE_SOURCE_DIR)/claude-plugin/.claude-plugin/plugin.json" ] \
		|| [ -L "$(RELEASE_SOURCE_DIR)/claude-plugin/.claude-plugin/plugin.json" ]; then \
		echo "_release-resume-run: tagged plugin manifest is missing or unsafe" >&2; \
		exit 1; \
	fi
	@expected=$$(echo "$(RELEASE_VERSION)" | sed 's/^v//'); \
	python3 -c 'import json, sys; from pathlib import Path; document = json.loads(Path(sys.argv[1]).read_text(encoding="utf-8")); sys.exit(f"_release-resume-run: tagged plugin version is not exact {sys.argv[2]}") if type(document) is not dict or document.get("version") != sys.argv[2] else None' \
		"$(RELEASE_SOURCE_DIR)/claude-plugin/.claude-plugin/plugin.json" "$$expected"
	$(MAKE) release-controller-source-check RELEASE_VERSION=$(RELEASE_VERSION)
	@./scripts/check-release-ci-contract.sh
	$(MAKE) release-auth-preflight
	@# A matching version stamp is necessary but not release authority. Prove
	@# that this exact tagged SHA completed every source-controlled
	@# push workflow on the release line's owning branch;
	@# The owning branch and current workflow catalog may legitimately have
	@# advanced since the tag was pushed.
	$(MAKE) _release-ci-wait-historical RELEASE_PIPELINE_ENTRY=release-resume
	$(MAKE) release-origin-check
	$(MAKE) release-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	@release_state=$$(./scripts/github-release-state.sh "$(RELEASE_VERSION)") || exit 1; \
	if [ "$$release_state" = existing ]; then \
		echo "release-resume: GitHub release exists; hydrating and verifying its signed asset set"; \
		$(MAKE) release-github-assets RELEASE_VERSION=$(RELEASE_VERSION); \
		printf '%s\n' existing >"$(DIST_DIR)/.canary-resume-github-state"; \
	elif [ "$$release_state" = absent ]; then \
		echo "release-resume: GitHub release absent; assembling a fresh signed asset set"; \
		$(MAKE) release-binaries RELEASE_VERSION=$(RELEASE_VERSION); \
		printf '%s\n' absent >"$(DIST_DIR)/.canary-resume-github-state"; \
	else \
		echo "release-resume: internal GitHub release state is invalid" >&2; \
		exit 1; \
	fi
	@plugin_ref=$$(./scripts/check-release-tag.sh --plugin-ref "$(RELEASE_VERSION)") || exit 1; \
	if git ls-remote --exit-code origin "$$plugin_ref" >/dev/null 2>&1; then \
		$(MAKE) release-plugin-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION); \
	else \
		if git show-ref --verify --quiet "$$plugin_ref"; then \
			./scripts/check-release-tag.sh --plugin-local "$(RELEASE_VERSION)" || exit 1; \
		else \
			msg="$${MESSAGE:-$(RELEASE_VERSION)}"; \
			claude plugin tag "$(RELEASE_SOURCE_DIR)/claude-plugin" --message "$$msg" && \
			./scripts/check-release-tag.sh --plugin-local "$(RELEASE_VERSION)" || exit 1; \
		fi; \
	fi
	@# Re-read the tagged SHA's latest attempts after all expensive recovery
	@# work and immediately before a missing plugin tag can be published.
	$(MAKE) _release-ci-wait-historical RELEASE_PIPELINE_ENTRY=release-resume
	$(MAKE) release-origin-check
	$(MAKE) release-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	@plugin_ref=$$(./scripts/check-release-tag.sh --plugin-ref "$(RELEASE_VERSION)") || exit 1; \
	if git ls-remote --exit-code origin "$$plugin_ref" >/dev/null 2>&1; then \
		echo "release-resume: plugin tag $$plugin_ref already on origin; verifying"; \
	else \
		git push --no-follow-tags origin "$$plugin_ref"; \
	fi
	$(MAKE) release-plugin-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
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
	@./scripts/check-public-self-update.sh "$(RELEASE_VERSION)"
	@./scripts/update-homebrew-tap.sh --skip-if-older "$(RELEASE_VERSION)"
	@echo
	@echo "Resumed $(RELEASE_VERSION):"
	@echo "  https://github.com/osauer/canary/releases/tag/$(RELEASE_VERSION)"

# Internal: release pipeline body; runs inside the worktree created by
# `make release`. Deliberately not advertised in `make help`.
_release-run:
	$(if $(filter default,$(origin MAKE)),,$(error _release-run: MAKE must not be overridden))
	$(if $(filter file,$(origin MAKEFLAGS)),,$(error _release-run: MAKEFLAGS must not be overridden))
	$(if $(release_unsafe_makeflags),$(error _release-run: unsafe Make flags are forbidden),)
	$(if $(filter file,$(origin MAKEFILE_LIST)),,$(error _release-run: MAKEFILE_LIST must not be overridden))
	$(if $(strip $(MAKEFILES)),$(error _release-run: MAKEFILES must be empty),)
	$(if $(filter 1,$(words $(MAKEFILE_LIST))),,$(error _release-run: exactly one makefile is required))
	$(if $(filter Makefile,$(MAKEFILE_LIST)),,$(error _release-run: only the canonical Makefile is allowed))
	$(if $(release_overridden_vars),$(error _release-run: release variables must not be overridden: $(release_overridden_vars)),)
	@if [ "$(MAKELEVEL)" -lt 1 ] || [ "$(RELEASE_PIPELINE_ENTRY)" != "release" ]; then \
		echo "_release-run: internal pipeline body; invoke 'make release RELEASE_VERSION=vX.Y.Z'" >&2; \
		exit 1; \
	fi
	@if ! echo "$(RELEASE_VERSION)" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$$'; then \
		echo "_release-run: RELEASE_VERSION must look like vX.Y.Z (got $(RELEASE_VERSION))" >&2; \
		exit 1; \
	fi
	@expected=$$(echo "$(RELEASE_VERSION)" | sed 's/^v//'); \
	if ! grep -q "\"version\": \"$$expected\"" claude-plugin/.claude-plugin/plugin.json; then \
		echo "_release-run: claude-plugin/.claude-plugin/plugin.json version != $$expected in the release commit — commit the stamp first" >&2; \
		grep '"version"' claude-plugin/.claude-plugin/plugin.json >&2; \
		exit 1; \
	fi
	@if [ -n "$$(git status --porcelain)" ]; then \
		echo "_release-run: release worktree is unexpectedly dirty" >&2; \
		git status --short >&2; \
		exit 1; \
	fi
	@# Every check from here to the push reads this worktree, whose index is
	@# the release commit, and none changes anything outside this machine.
	$(MAKE) release-origin-check
	$(MAKE) account-data-check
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
		echo "_release-run: refresh-spx-members produced uncommitted changes." >&2; \
		echo "        in your main checkout: make refresh-spx-members, commit, push, then re-run \`make release\`." >&2; \
		git status --short >&2; \
		exit 1; \
	fi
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
	@# The simulator tier drives the real daemon's order path against a
	@# simulated TWS on loopback (no broker, no network); hosted CI does not
	@# run it, so a tag never ships an order path it has not driven.
	$(MAKE) test-sim
	@# Land the release commit before anything expensive: the release ships
	@# exactly this commit, and origin/$(MAIN_BRANCH) must carry it. The push
	@# starts hosted CI, which runs while the store check and build do. Plain
	@# push refuses non-fast-forward, so origin moving since fire aborts here.
	git push --no-follow-tags origin HEAD:$(MAIN_BRANCH)
	@# Hosted CI runs no daemon against a store another build wrote. Prove
	@# here, before the tag, that this commit starts on the previous
	@# release's store and that release on this commit's (hermetic, the TWS
	@# simulator; see store-compat-check). The baseline is set empty here so
	@# neither the environment nor the command line can name another: it is
	@# the previous release.
	$(MAKE) store-compat-check STORE_COMPAT_PREVIOUS=
	@# No paper-session gate runs here. Both the place/ack/cancel round-trip
	@# and the read-only WhatIf preflight were removed on 2026-08-06 by
	@# operator decision: each demanded a paper TWS login and a human dialog
	@# click on every cut. The release no longer touches the order path at
	@# all — neither transmit nor preview — and performs no broker write.
	@# Build the release binary with the target version stamped BEFORE
	@# tagging — pass VERSION explicitly so the build doesn't fall back
	@# to `git describe` (which wouldn't see the tag yet). The smoke
	@# script asserts `bin/canary version == $(RELEASE_VERSION)`, so the
	@# stamp has to match.
	$(MAKE) build VERSION=$(RELEASE_VERSION)
	@# No broker gate runs here. release-smoke was removed from the pipeline
	@# on 2026-08-06 by operator decision, completing the same day's removal
	@# of the paper round-trip and the WhatIf preflight: the release is now
	@# hermetic and depends on no external service.
	@#
	@# What it asserted is not deleted — `make smoke` and `make smoke-fast`
	@# run the identical wire invariants (quote-spy, chain-iv-source,
	@# regime-subs, account-summary, gamma-no-wait-envelope,
	@# status-handshake) and stay available. The reasoning: four of the six
	@# check failures a daily operator hits within minutes, and gating a
	@# mechanical publishing step on a live market session made releases
	@# non-deterministic. The two that catch silently-wrong data
	@# (chain-iv-source, regime-subs) are better run on a cadence than once
	@# per cut, which is what the manual targets are for.
	@#
	@# What is no longer proven before a publish: that the shipped binary
	@# talks to IBKR correctly at all. Run `make smoke-fast` after a release
	@# that touched the wire path.
	@# The push-triggered workflows have run in parallel with the local gates.
	@# Before crossing the tag boundary, require the exact candidate SHA,
	@# workflow identity, latest rerun state, and the complete source-controlled
	@# CI + pages job inventory to be completed/success. Missing or unavailable
	@# evidence fails closed. Then pin the mutable main ref immediately before
	@# tagging; the later atomic tag push reasserts it at publication time.
	$(MAKE) release-ci-wait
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
	@plugin_ref=$$(./scripts/check-release-tag.sh --plugin-ref "$(RELEASE_VERSION)") || exit 1; \
	msg="$${MESSAGE:-$(RELEASE_VERSION)}"; \
	claude plugin tag claude-plugin --message "$$msg" && \
	./scripts/check-release-tag.sh --plugin-local "$(RELEASE_VERSION)" && \
	git push --no-follow-tags origin "$$plugin_ref"
	$(MAKE) release-plugin-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	@msg="$${MESSAGE:-$(RELEASE_VERSION)}"; \
	$(MAKE) _release-publish RELEASE_PIPELINE_ENTRY=release RELEASE_VERSION=$(RELEASE_VERSION) MESSAGE="$$msg"
	$(MAKE) release-github-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) release-plugin-tag-candidate-check RELEASE_VERSION=$(RELEASE_VERSION)
	$(MAKE) registry-publish-verify-first RELEASE_PIPELINE_ENTRY=release RELEASE_VERSION=$(RELEASE_VERSION)
	@./scripts/check-public-self-update.sh "$(RELEASE_VERSION)"
	@./scripts/update-homebrew-tap.sh --skip-if-older "$(RELEASE_VERSION)"
	@echo
	@echo "Released $(RELEASE_VERSION):"
	@echo "  https://github.com/osauer/canary/releases/tag/$(RELEASE_VERSION)"
	@echo
	@echo "Verify:"
	@echo "  bin/canary version"
	@echo "  test ! -e bin/ibkr && test ! -L bin/ibkr"
	@echo "  gh release view $(RELEASE_VERSION) --repo github.com/osauer/canary --json assets -q '.assets[].name'"
	@plugin_name=$$(sed -n 's/^[[:space:]]*\"name\":[[:space:]]*\"\\([^\"]*\\)\".*/\\1/p' claude-plugin/.claude-plugin/plugin.json | head -n1); \
	echo "  gh api repos/osauer/canary/git/refs/tags/$$plugin_name--$(RELEASE_VERSION) --jq '.object.sha'"
