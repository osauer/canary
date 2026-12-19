#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# The v3 to v4 import map is what the releases page says it is: the page's
# generated block matches the move map, and its rewrite command, run on a
# program that imports every importable v3 package, leaves no v3 path and
# builds against a git archive of HEAD, offline.

set -euo pipefail

repo_root="$(git rev-parse --show-toplevel)"
cd "$repo_root"
page=docs/docs/reference/releases.md

fail() {
	echo "importer-map test: $*" >&2
	exit 1
}

python3 scripts/importer-map.py --check >/dev/null || fail "the page's block differs from the move map"

# The command line from the page's own block.
command=$(awk '/importer-map:begin/,/importer-map:end/' "$page" | awk '/^```sh$/{f=1; next} /^```$/{f=0} f && /^perl /')
[ -n "$command" ] || fail "the block holds no perl rewrite command"
# The importable v3 packages: the table's left column, commands left out.
v3=()
while IFS= read -r p; do v3+=("$p"); done < <(awk '/importer-map:begin/,/importer-map:end/' "$page" | sed -n 's/^| `\(github[^`]*\)` | .*/\1/p' | grep -v '/cmd/')
[ "${#v3[@]}" -ge 7 ] || fail "the table names ${#v3[@]} importable packages, want at least 7"

work="$(mktemp -d "${TMPDIR:-/tmp}/canary-importer-map.XXXXXX")"
cleanup() {
	chmod -R u+w "$work" 2>/dev/null || true
	rm -rf "$work"
}
trap cleanup EXIT HUP INT TERM

mkdir -p "$work/src" "$work/consumer"
git archive --format=tar HEAD | tar -x -C "$work/src"
go_version="$(awk '/^go / { print $2; exit }' "$work/src/go.mod")"
{
	printf 'package main\n\nimport (\n'
	for p in "${v3[@]}"; do printf '\t_ "%s"\n' "$p"; done
	printf ')\n\nfunc main() {}\n'
} >"$work/consumer/main.go"
printf 'module example.test/consumer\n\ngo %s\n' "$go_version" >"$work/consumer/go.mod"

cd "$work/consumer"
git init -q && git add -A
eval "$command"
if grep -q 'osauer/canary/v3' main.go; then
	fail "the rewrite left a v3 path:"$'\n'"$(grep 'osauer/canary/v3' main.go)"
fi
# Offline stand-in for the page's go get and go mod tidy: require the module
# at v4.0.0 from the archive.
printf 'module example.test/consumer\n\ngo %s\n\nrequire github.com/osauer/canary/v4 v4.0.0\n\nreplace github.com/osauer/canary/v4 => ../src\n' "$go_version" >go.mod
cp "$work/src/go.sum" go.sum
if ! out=$(GOWORK=off GOPROXY=off GOFLAGS=-mod=mod go build -o /dev/null . 2>&1); then
	fail "the rewritten program does not build against HEAD:"$'\n'"$out"
fi
echo "importer-map test: the page's command moves ${#v3[@]} v3 imports to v4, and the program builds against HEAD"
