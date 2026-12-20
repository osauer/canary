#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Fixture test for check-no-dated-decisions.sh: a dated owner or operator
# decision and a local-time decision stamp fail in Markdown, Go and scripts;
# fixture timestamps, release history, page stamps and undated authority pass.

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
checker="$repo_root/scripts/check-no-dated-decisions.sh"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/canary-dated-test.XXXXXX")"
trap 'rm -rf "$test_root"' EXIT HUP INT TERM

fail() {
	echo "check-no-dated-decisions test: $*" >&2
	exit 1
}

write() {
	mkdir -p "$(dirname "$test_root/$1")"
	printf '%s\n' "$2" >"$test_root/$1"
}

# Allowed: these must not be named.
write ok.md $'Updated: 2026-12-19 09:47 CET\n<p>Updated: 2026-12-13 11:25 CET</p>\n更新：2026-12-15 21:55 CET\n## v1.0.0 — 2026-01-01 00:00 CET\n\nAdding one is the owner\'s decision.\nRun `canary recon equity --since 2026-12-01`.'
write internal/x/x.go $'package x\n\n// The owner sets this number.\nvar at = "2026-12-01T14:00:00Z"\nvar s = Stop{OwnerStop: 25, StartedAt: "2026-09-01"}'
write internal/x/stamp_test.go $'package x\n\nvar want = "# set in Desk 2026-10-06 14:05 CEST"'
write internal/x/testdata/fixture.json '{"decided":"owner, 2026-12-15 08:24 CET"}'
write CHANGELOG.md '## v4.0.0 — 2026-12-20 10:00 CET (owner decision 2026-12-19)'
write docs/docs/reference/releases.md '| 3.57.1 | 2026-12-19 18:19 CET | v3 fix |'
write .github/release-note-amendments.json '{"approved":"owner, 2026-12-01 09:00 CET"}'
git -C "$test_root" init -q
git -C "$test_root" add .
(cd "$test_root" && "$checker") >/dev/null 2>&1 || fail "a conforming tree failed: $(cd "$test_root" && "$checker" 2>&1)"

# Refused: each must be named.
write bad.md 'Staging ships switched on (owner, 2026-12-15 08:24 CET).'
write internal/x/y.go $'package x\n\n// Owner decision 2026-10-27: the cap is 10%.\nvar cap = 10'
write scripts/run.sh $'#!/bin/sh\n# trim automatically (operator instruction 2026-10-07)'
write AGENTS.md 'Since 2026-12-19 12:51 CET local main holds the v4 layout.'
write internal/x/owner_test.go $'package x\n\n// Owner, 2026-10-22 20:34 CEST: lower call delta for longer expiries.'
git -C "$test_root" add .
out="$(cd "$test_root" && "$checker" 2>&1)" && fail "passed with dated decisions"
for f in bad.md internal/x/y.go scripts/run.sh AGENTS.md internal/x/owner_test.go; do
	grep -qF "$f:" <<<"$out" || fail "did not name $f:"$'\n'"$out"
done
for f in ok.md internal/x/x.go stamp_test.go fixture.json CHANGELOG.md releases.md amendments; do
	grep -qF "$f" <<<"$out" && fail "named $f, which it must leave alone:"$'\n'"$out"
done
echo "dated decisions test: decisions fail, data and history pass"
