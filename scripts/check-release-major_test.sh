#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Fixture test for check-release-major.sh: a release version passes only on
# the major its tree's go.mod names.

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
check="$repo_root/scripts/check-release-major.sh"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/canary-release-major-test.XXXXXX")"
cleanup() {
	rm -rf "$test_root"
}
trap cleanup EXIT HUP INT TERM

fail() {
	echo "check-release-major test: $*" >&2
	exit 1
}

mod() {
	printf 'module %s\n\ngo 1.27.5\n' "$1" > "$test_root/go.mod"
}

passes() {
	"$check" "$1" "$test_root/go.mod" >/dev/null 2>&1 || fail "$1 on $(head -1 "$test_root/go.mod") was refused"
}

refused() {
	if "$check" "$1" "$test_root/go.mod" >"$test_root/out" 2>&1; then
		fail "$1 on $(head -1 "$test_root/go.mod") passed"
	fi
	grep -q "$2" "$test_root/out" || fail "$1: refusal does not say '$2': $(cat "$test_root/out")"
}

mod example.com/tool/v4
passes v4.0.0
passes v4.2.1-rc.1
refused v3.57.1 "this tree releases v4 versions only"
refused v5.0.0 "this tree is module example.com/tool/v4"
refused 4.0.0 "must look like vX.Y.Z"

mod example.com/tool
passes v0.9.0
passes v1.4.2
refused v2.0.0 "needs a module path ending in /v2"

# The repository's own module and the next release agree.
"$check" v4.0.0 "$repo_root/go.mod" >/dev/null 2>&1 || fail "v4.0.0 was refused on this repository's go.mod"

echo "check-release-major test: OK"
