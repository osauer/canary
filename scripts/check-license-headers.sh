#!/bin/sh
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Every hand-written source file starts with the copyright and licence lines,
# so a file copied on its own still carries the notice the MIT licence asks a
# copier to keep: Go, shell, JavaScript and Node modules, Python, CSS, the
# app's HTML, the Makefile and extensionless executable scripts, each in its
# own comment form. Generated files, test fixtures, the code generated from
# the vendored OpenD definitions and the published site pages under docs/
# (content the site generator and its checks own) are not marked here.
#
#   scripts/check-license-headers.sh         list files without the header, exit 1
#   scripts/check-license-headers.sh --fix   add it to those files
set -eu

cd "$(git rev-parse --show-toplevel)"

holder='Copyright (c) 2026 Oliver Sauer'
spdx='SPDX-License-Identifier: MIT'
fix=0
[ "${1:-}" = "--fix" ] && fix=1

# covered lists the tracked files the notice applies to, one per line.
covered() {
	git ls-files '*.go' '*.sh' '*.js' '*.mjs' '*.py' '*.css' '*.html' 'Makefile'
	# Extensionless executables that start with a shebang (scripts/pre-commit).
	git ls-files -s | awk '$1 == "100755" { print $4 }' | while IFS= read -r f; do
		case "${f##*/}" in *.*) continue ;; esac
		[ -f "$f" ] && head -c 2 "$f" | grep -q '^#!' && printf '%s\n' "$f"
	done
}

missing=0
for f in $(covered | sort -u); do
	[ -f "$f" ] || continue
	case "$f" in
	testdata/* | */testdata/* | pkg/futu/internal/pb/* | docs/*) continue ;;
	esac
	if head -n 5 "$f" | grep -q 'Code generated .* DO NOT EDIT'; then
		continue
	fi
	if head -n 3 "$f" | grep -qF "$holder" && head -n 3 "$f" | grep -qF "$spdx"; then
		continue
	fi
	if [ "$fix" -eq 0 ]; then
		echo "license header missing: $f" >&2
		missing=1
		continue
	fi
	case "$f" in
	*.go | *.js | *.mjs) first="// $holder" second="// $spdx" ;;
	*.css) first="/* $holder" second="   $spdx */" ;;
	*.html) first="<!-- $holder" second="     $spdx -->" ;;
	*) first="# $holder" second="# $spdx" ;;
	esac
	tmp=$(mktemp)
	awk -v first="$first" -v second="$second" '
		function header() { print first; print second; pending = 1 }
		NR == 1 && (/^#!/ || tolower($0) ~ /^<!doctype/) { print; header(); next }
		NR == 1 { header() }
		pending { if ($0 != "") print ""; pending = 0 }
		{ print }
	' "$f" >"$tmp"
	cat "$tmp" >"$f"
	rm -f "$tmp"
done

if [ "$missing" -ne 0 ]; then
	echo "add the header with: scripts/check-license-headers.sh --fix" >&2
	exit 1
fi
