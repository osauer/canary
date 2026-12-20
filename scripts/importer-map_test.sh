#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# The v3 to v4 import map is what the releases page says it is: the page's
# generated block matches the move map and names only paths the last v3
# release held, and its rewrite command, run on a program that imports every
# importable v3 package in every import form, moves every import, leaves a
# string that names the v3 module as it is (also after a one-line import
# block, in the same file and the next), rewrites a v3 path below the module
# in comments and strings as the page says, reaches a file whose path holds a
# space, starts nothing when the module has no Go files, and the program
# builds against a git archive of HEAD, offline.
#
# A pipe into an early-exiting reader (grep -q) can kill its writer with
# SIGPIPE, which pipefail reports as a failure: listings are captured first
# and tested from a here-string.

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
command=$(awk '/importer-map:begin/,/importer-map:end/' "$page" | awk '/^```sh$/{f=1; next} /^```$/{f=0} f && /perl -pi/')
[ -n "$command" ] || fail "the block holds no perl rewrite command"
# The importable v3 packages: the table's left column, commands left out.
v3=()
while IFS= read -r p; do v3+=("$p"); done < <(awk '/importer-map:begin/,/importer-map:end/' "$page" | sed -n 's/^| `\(github[^`]*\)` | .*/\1/p' | grep -v '/cmd/')
[ "${#v3[@]}" -ge 7 ] || fail "the table names ${#v3[@]} importable packages, want at least 7"

# Every v3 path the block names, in the table or in the list of packages that
# moved under internal/, was a package of the last v3 release, and none of
# the generator's never-released directories is named. The tag is the
# evidence; a shallow checkout without it skips this part.
block=$(awk '/importer-map:begin/,/importer-map:end/' "$page")
unreleased=$(python3 -c 'import importlib.util as u; s = u.spec_from_file_location("m", "scripts/importer-map.py"); m = u.module_from_spec(s); s.loader.exec_module(m); print("\n".join(sorted(m.UNRELEASED)))')
named=$(
	printf '%s\n' "$block" | sed -n 's/^| `github\.com\/osauer\/canary\/v3\/*\([^`]*\)` | .*/\1/p'
	printf '%s\n' "$block" | sed -n '/moved under `internal\/`/,/^$/p' | grep -o '`[^`]*`' | tr -d '`' | grep -v -e '^github\.com/' -e '^internal/$'
)
[ "$(printf '%s\n' "$named" | grep -c .)" -ge 20 ] || fail "the block names $(printf '%s\n' "$named" | grep -c .) v3 paths, want at least 20"
while IFS= read -r d; do
	[ -n "$d" ] || continue
	if grep -qxF "$d" <<<"$named"; then fail "the block names $d, which no v3 release held"; fi
done <<<"$unreleased"
if git rev-parse -q --verify 'v3.57.0^{tree}' >/dev/null; then
	while IFS= read -r d; do
		listing=$(git ls-tree --name-only "v3.57.0:$d" 2>/dev/null) || listing=
		grep -q '\.go$' <<<"$listing" || fail "the block names ${d:-the module root} as a v3 package; v3.57.0 has no Go files there"
	done <<<"$named"
	while IFS= read -r d; do
		[ -n "$d" ] || continue
		listing=$(git ls-tree --name-only "v3.57.0:$d" 2>/dev/null) || listing=
		if grep -q '\.go$' <<<"$listing"; then fail "UNRELEASED names $d, which v3.57.0 holds"; fi
	done <<<"$unreleased"
fi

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
# A string that names the v3 module is not an import: the command must leave
# it as it is, while every form of import line in the same program moves.
cat >"$work/consumer/module.go" <<'EOF'
package main

import canary "github.com/osauer/canary/v3" // the client

import (
	"fmt"

	client "github.com/osauer/canary/v3"
	_ "github.com/osauer/canary/v3" // registered for its side effects
)

const module = "github.com/osauer/canary/v3"

var _ = fmt.Sprint(module, canary.Options{}, client.Options{})
EOF
cat >"$work/consumer/dot.go" <<'EOF'
package main

import . "github.com/osauer/canary/v3"

import "github.com/osauer/canary/v3"

import raw `github.com/osauer/canary/v3` /* a raw string */

var _ Options = canary.Options{}

var _ = raw.Options{}
EOF
# A one-line import block opens no block: a module string after it, in the
# same file and in the next one, stays as it is.
cat >"$work/consumer/inline.go" <<'EOF'
package main

import ("fmt")

var _ = fmt.Sprint(inlineModule(), laterModule())

func inlineModule() string {
	return "github.com/osauer/canary/v3"
}
EOF
cat >"$work/consumer/later.go" <<'EOF'
package main

func laterModule() string {
	return "github.com/osauer/canary/v3"
}
EOF
# A v3 path below the module root moves in comments and strings too.
cat >"$work/consumer/paths.go" <<'EOF'
package main

// The wire client is github.com/osauer/canary/v3/pkg/ibkr.
const wire = "github.com/osauer/canary/v3/pkg/ibkr"
EOF
# A file whose path holds a space; outside the built package.
mkdir "$work/consumer/with space"
cat >"$work/consumer/with space/spaced.go" <<'EOF'
package spaced

import "github.com/osauer/canary/v3"

var _ = canary.Options{}
EOF
kept=$'const module = "github.com/osauer/canary/v3"\n\treturn "github.com/osauer/canary/v3"'
printf 'module example.test/consumer\n\ngo %s\n' "$go_version" >"$work/consumer/go.mod"

# With no Go files, the command must start nothing; a perl started with no
# files would copy its stdin to its output.
mkdir "$work/empty"
(
	cd "$work/empty"
	git init -q
	out=$(eval "$command" <<<'read from stdin' 2>&1) || fail "the command fails in a module with no Go files:"$'\n'"$out"
	[ -z "$out" ] || fail "the command ran in a module with no Go files:"$'\n'"$out"
)

cd "$work/consumer"
git init -q && git add -A
eval "$command"
for f in module.go inline.go later.go; do
	grep -q 'canary/v3"$' "$f" || fail "the rewrite changed a string that names the v3 module in $f:"$'\n'"$(cat "$f")"
done
if left=$(grep -rn 'osauer/canary/v3' --include='*.go' . | grep -vF "$kept"); then
	fail "the rewrite left a v3 path:"$'\n'"$left"
fi
grep -qxF '// The wire client is github.com/osauer/canary/v4/pkg/ibkr.' paths.go || fail "the rewrite left a v3 path in a comment"
grep -qxF 'import "github.com/osauer/canary/v4/pkg/canary"' "with space/spaced.go" || fail "the rewrite missed a file whose path holds a space"
# Offline stand-in for the page's go get and go mod tidy: require the module
# at v4.0.0 from the archive.
printf 'module example.test/consumer\n\ngo %s\n\nrequire github.com/osauer/canary/v4 v4.0.0\n\nreplace github.com/osauer/canary/v4 => ../src\n' "$go_version" >go.mod
cp "$work/src/go.sum" go.sum
if ! out=$(GOWORK=off GOPROXY=off GOFLAGS=-mod=mod go build -o /dev/null . 2>&1); then
	fail "the rewritten program does not build against HEAD:"$'\n'"$out"
fi
echo "importer-map test: the page's command moves ${#v3[@]} v3 imports to v4, and the program builds against HEAD"
