#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Build a scratch module that imports the public packages, as an outside
# consumer would, against a `git archive` export of a commit. Only committed
# files count, the way a module proxy serves them.
#
#   scripts/consumer-build.sh
#
# Environment:
#   CONSUMER_REF       commit to export (default HEAD)
#   CONSUMER_MODULE    module path the consumer requires
#                      (default github.com/osauer/canary/v4)
#   CONSUMER_PACKAGES  package directories to import, "." for the module
#                      root (default: the 8 public packages under pkg/)
#
# The build is offline (GOPROXY=off, GOWORK=off): it reads only the module
# cache, so a missing dependency fails here instead of being fetched.

set -euo pipefail

repo_root="$(git rev-parse --show-toplevel)"
ref="${CONSUMER_REF:-HEAD}"
module="${CONSUMER_MODULE:-github.com/osauer/canary/v4}"
if [ -n "${CONSUMER_PACKAGES:-}" ]; then
	packages="$CONSUMER_PACKAGES"
else
	packages="pkg/canary pkg/canarytest pkg/canarytest/policyfile pkg/canaryrpc pkg/futu pkg/futu/futusim pkg/ibkr pkg/ibkr/twssim"
fi
commit="$(git -C "$repo_root" rev-parse --short "$ref^{commit}")"

work="$(mktemp -d "${TMPDIR:-/tmp}/canary-consumer-build.XXXXXX")"
cleanup() {
	chmod -R u+w "$work" 2>/dev/null || true
	rm -rf "$work"
}
trap cleanup EXIT HUP INT TERM

mkdir -p "$work/src" "$work/consumer"
git -C "$repo_root" archive --format=tar -o "$work/src.tar" "$ref"
tar -xf "$work/src.tar" -C "$work/src"
rm -f "$work/src.tar"

fail=0
declared="$(awk '/^module / { print $2; exit }' "$work/src/go.mod")"
if [ "$declared" != "$module" ]; then
	echo "consumer build: $commit declares module $declared, the consumer requires $module" >&2
	fail=1
fi
imports=""
count=0
for pkg in $packages; do
	count=$((count + 1))
	if [ "$pkg" = . ]; then
		dir="$work/src"
		path="$module"
	else
		dir="$work/src/$pkg"
		path="$module/$pkg"
	fi
	found=0
	for f in "$dir"/*.go; do
		case "$f" in
		*_test.go) ;;
		*) [ -e "$f" ] && found=1 ;;
		esac
	done
	if [ "$found" -eq 0 ]; then
		echo "consumer build: $commit has no Go package at $pkg" >&2
		fail=1
	fi
	imports="$imports	_ \"$path\""$'\n'
done
if [ "$fail" -ne 0 ]; then
	echo "consumer build: $commit cannot serve the $count public packages at $module" >&2
	exit 1
fi

major="${module##*/}"
case "$major" in
v[0-9]*) version="$major.0.0" ;;
*) version="v0.0.0" ;;
esac
go_version="$(awk '/^go / { print $2; exit }' "$work/src/go.mod")"
cat >"$work/consumer/go.mod" <<MOD
module example.test/consumer

go $go_version

require $module $version

replace $module => ../src
MOD
cp "$work/src/go.sum" "$work/consumer/go.sum"
printf 'package main\n\nimport (\n%s)\n\nfunc main() {}\n' "$imports" >"$work/consumer/main.go"

if ! (cd "$work/consumer" && GOWORK=off GOPROXY=off GOFLAGS=-mod=mod go build -o /dev/null . 2>&1); then
	echo "consumer build: a consumer of $module at $commit does not build" >&2
	exit 1
fi
echo "consumer build: a consumer importing $count packages of $module builds against $commit"
