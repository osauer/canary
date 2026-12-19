#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Fixture test for consumer-build.sh: a committed module whose path and
# packages match builds; a different module major, a missing package, and a
# package that compiles only with an uncommitted fix each fail.

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
builder="$repo_root/scripts/consumer-build.sh"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/canary-consumer-build-test.XXXXXX")"
cleanup() {
	rm -rf "$test_root"
}
trap cleanup EXIT HUP INT TERM

fail() {
	echo "consumer-build test: $*" >&2
	exit 1
}

write() {
	mkdir -p "$(dirname "$test_root/$1")"
	printf '%s\n' "$2" >"$test_root/$1"
}

run() {
	(cd "$test_root" && CONSUMER_MODULE=example.test/lib/v2 "$builder" 2>&1)
}

expect_fail() {
	local out
	if out="$(run)"; then
		fail "passed, want a failure naming '$1':"$'\n'"$out"
	fi
	grep -qF -- "$1" <<<"$out" || fail "failed without naming '$1':"$'\n'"$out"
}

commit() {
	git -C "$test_root" add -A
	git -C "$test_root" -c user.name=t -c user.email=t@example.test commit -q -m "$1"
}

go_version="$(go env GOVERSION | sed 's/^go//')"
write go.mod $'module example.test/lib/v2\n\ngo '"$go_version"
write go.sum ''
write scripts/layout/public.tsv $'# kind\tdirectory\treason\npackage\tpkg/a\tfirst\npackage\tpkg/a/b\tsecond'
write pkg/a/a.go $'package a\n\n// A is exported.\nconst A = 1'
write pkg/a/b/b.go $'package b\n\nimport "example.test/lib/v2/pkg/a"\n\n// B is exported.\nconst B = a.A'
git -C "$test_root" init -q
commit "conforming"

out="$(run)" || fail "a conforming module failed:"$'\n'"$out"
grep -qF "importing 2 packages of example.test/lib/v2 builds" <<<"$out" || fail "unexpected output: $out"

# The consumer asks for a major the commit does not declare.
out="$(cd "$test_root" && CONSUMER_MODULE=example.test/lib/v3 "$builder" 2>&1)" && fail "a v3 consumer built against a v2 module"
grep -qF "declares module example.test/lib/v2, the consumer requires example.test/lib/v3" <<<"$out" || fail "wrong major failed without saying so: $out"

# A listed package that is not in the commit.
git -C "$test_root" mv pkg/a/b pkg/c
commit "move b"
expect_fail "has no Go package at pkg/a/b"
git -C "$test_root" mv pkg/c pkg/a/b
commit "restore b"

# Only the commit counts: a fix left in the working tree does not.
write pkg/a/a.go $'package a\n\n// A is exported.\nconst A = undefined'
commit "break a"
write pkg/a/a.go $'package a\n\n// A is exported.\nconst A = 1'
expect_fail "does not build"
