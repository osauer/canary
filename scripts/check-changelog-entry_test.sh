#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

set -euo pipefail

repo_root="$(CDPATH= cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
checker="$repo_root/scripts/check-changelog-entry.sh"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/canary-changelog-entry-test.XXXXXX")"
cleanup() {
	rm -rf -- "$test_root"
}
trap cleanup EXIT HUP INT TERM

fixture="$test_root/CHANGELOG.md"
cat >"$fixture" <<'EOF'
# Changelog
All notable changes to this project are documented here. The project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html), and release entries follow [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) categories (Added / Changed / Deprecated / Removed / Fixed / Security).

## v9.8.7 — 2001-02-03 04:05 UTC

### What's new

Historical recovery uses the release tag's own public record.

### Fixed

- Preserved exact release notes during delayed recovery.
EOF

RELEASE_VERSION=v9.8.7 CHANGELOG_PATH="$fixture" CHANGELOG_HISTORICAL=1 \
	"$checker" >/dev/null

if RELEASE_VERSION=v9.8.7 CHANGELOG_PATH="$fixture" \
	"$checker" >"$test_root/output" 2>&1; then
	echo "check-changelog-entry test: current release accepted historical date" >&2
	exit 1
fi

if RELEASE_VERSION=v1.2.3 CHANGELOG_PATH="$fixture" CHANGELOG_HISTORICAL=1 \
	"$checker" >"$test_root/output" 2>&1; then
	echo "check-changelog-entry test: historical mode accepted wrong top version" >&2
	exit 1
fi

ln -s "$fixture" "$test_root/symlink.md"
if RELEASE_VERSION=v9.8.7 CHANGELOG_PATH="$test_root/symlink.md" CHANGELOG_HISTORICAL=1 \
	"$checker" >"$test_root/output" 2>&1; then
	echo "check-changelog-entry test: historical mode accepted symlink input" >&2
	exit 1
fi

if RELEASE_VERSION=v9.8.7 CHANGELOG_PATH="$fixture" CHANGELOG_HISTORICAL=yes \
	"$checker" >"$test_root/output" 2>&1; then
	echo "check-changelog-entry test: accepted invalid historical mode" >&2
	exit 1
fi

if make -s -C "$repo_root" changelog-lint \
	RELEASE_VERSION=v9.8.7 \
	CHANGELOG_PATH="$fixture" \
	CHANGELOG_HISTORICAL=1 >"$test_root/output" 2>&1; then
	echo "check-changelog-entry test: Make override bypassed current-release authority" >&2
	exit 1
fi

# A release entry that swallowed the previous release's sections: its heading
# was renamed instead of a new entry being added above it.
today="$(date +%Y-%m-%d)"
current="$test_root/current.md"
head -n 2 "$fixture" >"$current"
cat >>"$current" <<EOF

## v9.8.8 — $today 04:05 UTC

### What's new

- A new thing.

### Changed

- One behaviour.

## v9.8.7 — 2001-02-03 04:05 UTC

### What's new

- The earlier thing.

### Fixed

- The earlier fix.
EOF
RELEASE_VERSION=v9.8.8 CHANGELOG_PATH="$current" "$checker" >/dev/null

grep -v '^## v9.8.7 ' "$current" >"$test_root/swallowed.md"
if RELEASE_VERSION=v9.8.8 CHANGELOG_PATH="$test_root/swallowed.md" \
	"$checker" >"$test_root/output" 2>&1; then
	echo "check-changelog-entry test: accepted an entry holding the previous release's sections" >&2
	exit 1
fi
grep -q "more than once" "$test_root/output" || {
	echo "check-changelog-entry test: swallowed entry failed for another reason" >&2
	exit 1
}

echo "check-changelog-entry test: PASS"
