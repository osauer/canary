#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

set -euo pipefail

unset GIT_CONFIG_COUNT GIT_CONFIG_PARAMETERS GIT_CONFIG_SYSTEM
export GIT_CONFIG_NOSYSTEM=1
export GIT_CONFIG_GLOBAL=/dev/null

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
checker="$repo_root/scripts/check-release-line.sh"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/canary-release-line-test.XXXXXX")"
trap 'rm -rf "$test_root"' EXIT HUP INT TERM
repo="$test_root/repo"

fail() {
	echo "check-release-line test: $*" >&2
	exit 1
}

expect_line() {
	local version="$1" want="$2" got
	got="$(cd "$repo" && "$checker" "$version")" || fail "$version was refused, want $want"
	[ "$got" = "$want" ] || fail "$version maps to $got, want $want"
}

expect_refused() {
	if (cd "$repo" && "$checker" "$1" >/dev/null 2>&1); then
		fail "$1 was accepted"
	fi
}

git init -q "$repo"
git -C "$repo" config user.name "Canary Line Test"
git -C "$repo" config user.email "line-test@example.invalid"
printf 'module example.invalid/canary/v4\n\ngo 1.26\n' >"$repo/go.mod"
git -C "$repo" add go.mod
git -C "$repo" commit -q -m v4
git -C "$repo" tag v2.8.5
git -C "$repo" tag v3.57.1
git -C "$repo" tag v4.0.0

# The tree's own major releases from main; every older major from its line.
expect_line v4.0.1 main
expect_line v4.1.0-rc.1 main
expect_line v3.57.2 release/3.x
expect_line v2.8.6 release/2.x
expect_line v1.9.9 release/1.x
# No line exists above the newest major, and a malformed version names none.
expect_refused v5.0.0
expect_refused v4.0
expect_refused 'v4.0.1/../x'

# A maintenance branch: go.mod names the older major, but the newer major's
# tag keeps that major off main.
printf 'module example.invalid/canary/v3\n\ngo 1.26\n' >"$repo/go.mod"
git -C "$repo" commit -q -am v3
expect_line v3.57.2 release/3.x
expect_line v4.0.1 main

# Main after the move to a new major, before that major's first tag: go.mod
# already moves the older major off main.
printf 'module example.invalid/canary/v5\n\ngo 1.26\n' >"$repo/go.mod"
git -C "$repo" commit -q -am v5
expect_line v5.0.0 main
expect_line v4.0.2 release/4.x

# A prerelease tag of a higher major does not move the line; a stable one does.
printf 'module example.invalid/canary/v4\n\ngo 1.26\n' >"$repo/go.mod"
git -C "$repo" commit -q -am back-to-v4
git -C "$repo" tag v5.0.0-rc.1
expect_line v4.0.2 main
git -C "$repo" tag v5.0.0
expect_line v4.0.2 release/4.x

# No go.mod, no answer.
git -C "$repo" rm -q go.mod
expect_refused v4.0.2

echo "check-release-line test: OK"
