#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Fixture test for check-layout.sh: a tree that matches its lists passes, and
# each clause fails on the defect it names: a root entry outside the
# allowlist or missing from the tree, a public package outside the list, a
# command outside cmd/, Go under scripts/, a pinned path that moved, a build
# file that names a moved path under its old place.

set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
checker="$repo_root/scripts/check-layout.sh"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/canary-layout-test.XXXXXX")"
cleanup() {
	rm -rf "$test_root"
}
trap cleanup EXIT HUP INT TERM

fail() {
	echo "check-layout test: $*" >&2
	exit 1
}

write() {
	mkdir -p "$(dirname "$test_root/$1")"
	printf '%s\n' "$2" >"$test_root/$1"
}

# expect_fail mode pattern: the checker exits 1 and says pattern.
expect_fail() {
	local out
	if out="$(cd "$test_root" && "$checker" "$1" 2>&1)"; then
		fail "$1 passed, want a failure naming '$2':"$'\n'"$out"
	fi
	grep -qF -- "$2" <<<"$out" || fail "$1 failed without naming '$2':"$'\n'"$out"
}

expect_pass() {
	local out
	out="$(cd "$test_root" && "$checker" "$1" 2>&1)" || fail "$1 failed on a conforming tree:"$'\n'"$out"
}

write scripts/layout/root.tsv $'# entry\treason\n.gitignore\tignore rules\ndocs\tpages\ngo.mod\tmodule\ncmd\tbinaries\ninternal\thidden\npkg\tpublic\nscripts\ttooling\ntest\ttests\ntools\tmodules'
write scripts/layout/public.tsv $'# kind\tdirectory\treason\npackage\tpkg/client\tthe client\ncommand\tcmd/app\tthe binary'
write scripts/layout/pinned.tsv $'# path\theld by\ncmd/app\tinstall docs\npkg/client/client.go\tdeep link\ndocs/page.md#keep-me\theading link'
write docs/page.md $'# Page\n\n## Keep me\n\nText.'
write .gitignore 'tmp/'
write go.mod $'module example.test/fixture\n\ngo 1.22'
write cmd/app/main.go 'package main'
write internal/thing/thing.go 'package thing'
write internal/cmd/devtool/main.go 'package main'
write pkg/client/client.go 'package client'
write pkg/client/client_test.go 'package client_test'
write pkg/client/testdata/fixture.go 'package fixture'
write scripts/run.sh 'echo hi'
write test/integration/it_test.go 'package integration'
write tools/go.mod $'module example.test/tools\n\ngo 1.22'
write tools/lint/main.go 'package main'
write tools/lib/lib.go 'package lib'
write tmp/probe/main.go 'package main'
git -C "$test_root" init -q
git -C "$test_root" add .

expect_pass layout
expect_pass pinned

# The root: an entry outside the allowlist, then one the allowlist names
# that the tree lacks.
write stray.go 'package fixture'
git -C "$test_root" add stray.go
expect_fail layout "not allowed: stray.go"
expect_fail layout "layout package: 2 public packages against 1 allowed"
git -C "$test_root" rm -q --cached stray.go
rm "$test_root/stray.go"
git -C "$test_root" rm -q -r --cached test
rm -rf "$test_root/test"
expect_fail layout "absent: test"
write test/integration/it_test.go 'package integration'
git -C "$test_root" add test
expect_pass layout

# A public package outside pkg/, and a command outside cmd/.
write extra/extra.go 'package extra'
printf 'extra\tnot allowed\n' >>"$test_root/scripts/layout/root.tsv"
git -C "$test_root" add extra
expect_fail layout "not allowed: extra"
git -C "$test_root" rm -q -r --cached extra
rm -rf "$test_root/extra"
sed -i.bak '$d' "$test_root/scripts/layout/root.tsv" && rm "$test_root/scripts/layout/root.tsv.bak"
write cmd/devtool/main.go 'package main'
git -C "$test_root" add cmd/devtool
expect_fail layout "layout command: 2 commands outside internal/ against 1 allowed"
git -C "$test_root" rm -q -r --cached cmd/devtool
rm -rf "$test_root/cmd/devtool"

# Go under scripts/, as a command or as its own module.
write scripts/gen/main.go 'package main'
git -C "$test_root" add scripts/gen
expect_fail layout "1 Go files under scripts/"
git -C "$test_root" rm -q -r --cached scripts/gen
rm -rf "$test_root/scripts/gen"
expect_pass layout

# A pinned path that moved fails until the list or the tree is fixed; a
# staged move counts before it is committed.
git -C "$test_root" mv pkg/client/client.go pkg/client/api.go
expect_fail pinned "pinned path missing: pkg/client/client.go"
expect_fail pinned "1 of 3 pinned paths"
git -C "$test_root" mv pkg/client/api.go pkg/client/client.go
git -C "$test_root" mv cmd/app cmd/tool
expect_fail pinned "pinned path missing: cmd/app"
git -C "$test_root" mv cmd/tool cmd/app

# A build file that names a path under its old place fails; the new place,
# and a longer path that merely ends in the old one, pass.
write scripts/layout/moves.tsv $'# old path\tnew path\tkind\nweb/ui/app.js\tinternal/ui/app.js\tmove'
write internal/ui/app.js 'app'
write Makefile $'render:\n\tnode run.mjs --root "$(CURDIR)/internal/ui" --also pkg/web/ui/x'
git -C "$test_root" add scripts/layout/moves.tsv internal/ui Makefile
expect_pass moved
write Makefile $'render:\n\tnode run.mjs --root "$(CURDIR)/web/ui"'
expect_fail moved "moved path named: web/ui in Makefile:2"
write Makefile $'render:\n\ttest -f "$(SOURCE_DIR)/web/ui/app.js"'
expect_fail moved "moved path named: web/ui/app.js in Makefile:2"
write .github/workflows/ci.yml $'steps:\n  - run: npm ci --prefix web/ui'
write Makefile $'render:\n\tnode run.mjs'
git -C "$test_root" add .github
expect_fail moved "moved path named: web/ui in .github/workflows/ci.yml:2"
git -C "$test_root" rm -q -f .github/workflows/ci.yml
expect_pass moved

# A pinned heading: renaming it breaks every link to its anchor, while an
# explicit id keeps the anchor whatever the heading says.
write docs/page.md $'# Page\n\n## Keep this\n\nText.'
expect_fail pinned "pinned heading missing: docs/page.md#keep-me"
expect_fail pinned "1 of 1 pinned headings are gone"
write docs/page.md $'# Page\n\n## Behalten {#keep-me}\n\nText.'
expect_pass pinned
git -C "$test_root" rm -q -f docs/page.md
expect_fail pinned "pinned path missing: docs/page.md"
