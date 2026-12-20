#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
checker="$repo_root/scripts/check-release-boundary.sh"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/canary-release-boundary-test.XXXXXX")"
trap 'rm -rf "$test_root"' EXIT HUP INT TERM

# The checked-in controller is the canonical positive witness.
"$checker" "$repo_root" >/dev/null

fixture="$test_root/repo"
mkdir -p "$fixture/.github"
cp "$repo_root/Makefile" "$fixture/Makefile"
cp -R "$repo_root/scripts" "$fixture/scripts"
cp -R "$repo_root/.github/workflows" "$fixture/.github/"

expect_rejected() {
	local mode="$1" relative backup="$test_root/$1.backup"
	case "$mode" in
	non-atomic | update-before-registry | push-before-checks | front-door-push | latest-always | latest-undecided | line-v2-only) relative=Makefile ;;
	pages-all-branches) relative=.github/workflows/pages-deploy.yml ;;
	ci-one-maintenance-branch) relative=.github/workflows/ci.yml ;;
	registry-main | registry-line-main) relative=.github/workflows/registry-publish.yml ;;
	*) echo "check-release-boundary test: unknown mutation $mode" >&2; exit 2 ;;
	esac
	cp "$fixture/$relative" "$backup"
	python3 - "$fixture" "$mode" <<'PY'
import sys
from pathlib import Path

root, mode = Path(sys.argv[1]), sys.argv[2]
mutations = {
    "non-atomic": ("Makefile", "git push --no-follow-tags --atomic origin HEAD:$(MAIN_BRANCH) $(RELEASE_VERSION)", "git push --no-follow-tags origin $(RELEASE_VERSION)"),
    "update-before-registry": ("Makefile", "\t$(MAKE) registry-publish-verify-first RELEASE_PIPELINE_ENTRY=release RELEASE_VERSION=$(RELEASE_VERSION)\n\t@./scripts/check-public-self-update.sh \"$(RELEASE_VERSION)\"", "\t@./scripts/check-public-self-update.sh \"$(RELEASE_VERSION)\"\n\t$(MAKE) registry-publish-verify-first RELEASE_PIPELINE_ENTRY=release RELEASE_VERSION=$(RELEASE_VERSION)"),
    # The candidate may not reach the public branch ahead of the local checks.
    "push-before-checks": ("Makefile", "\t$(MAKE) release-origin-check\n\t$(MAKE) account-data-check\n\t@# Auth preflight", "\t$(MAKE) release-origin-check\n\t$(MAKE) account-data-check\n\tgit push --no-follow-tags origin HEAD:$(MAIN_BRANCH)\n\t@# Auth preflight"),
    "front-door-push": ("Makefile", "\t@# Nothing is pushed from this checkout.", "\tgit push --no-follow-tags origin HEAD:$(MAIN_BRANCH)\n\t@# Nothing is pushed from this checkout."),
    "pages-all-branches": (".github/workflows/pages-deploy.yml", "    branches: [main]", "    branches: [main, release/2.x]"),
    # A maintenance release must not take GitHub's Latest mark by default.
    "latest-always": ("Makefile", "--draft=false --latest=$$latest", "--draft=false --latest"),
    "latest-undecided": ("Makefile", 'latest=$$(./scripts/check-release-latest.sh "$(RELEASE_VERSION)") && ', 'latest=true && '),
    # Every older major maps to its own branch, not just v2.
    "line-v2-only": ("Makefile", "MAIN_BRANCH ?= $(if $(RELEASE_VERSION),$(shell ./scripts/check-release-line.sh '$(RELEASE_VERSION)'),main)", "MAIN_BRANCH ?= $(if $(filter v2.%,$(RELEASE_VERSION)),release/2.x,main)"),
    "ci-one-maintenance-branch": (".github/workflows/ci.yml", '    branches: [main, "release/*.x"]', "    branches: [main, release/2.x]"),
    "registry-main": (".github/workflows/registry-publish.yml", '-sha "$release_sha" -branch "$release_branch" -event push', '-sha "$release_sha" -branch main -event push'),
    "registry-line-main": (".github/workflows/registry-publish.yml", 'release_branch="$(./scripts/check-release-line.sh "$tag")"', "release_branch=main"),
}
relative, old, new = mutations[mode]
path = root / relative
text = path.read_text()
if old not in text:
    raise SystemExit(f"{mode} witness missing")
path.write_text(text.replace(old, new, 1))
PY
	if "$checker" "$fixture" >/dev/null 2>&1; then
		echo "check-release-boundary test: $mode mutation passed" >&2
		exit 1
	fi
	cp "$backup" "$fixture/$relative"
}

expect_rejected non-atomic
expect_rejected update-before-registry
expect_rejected push-before-checks
expect_rejected front-door-push
expect_rejected pages-all-branches
expect_rejected registry-main
expect_rejected registry-line-main
expect_rejected latest-always
expect_rejected latest-undecided
expect_rejected line-v2-only
expect_rejected ci-one-maintenance-branch

echo "check-release-boundary test: OK"
