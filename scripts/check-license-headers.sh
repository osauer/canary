#!/bin/sh
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Every hand-written Go, shell and JavaScript file starts with the copyright
# and licence lines, so a file copied on its own still carries the notice the
# MIT licence asks a copier to keep. Generated files, test fixtures and the
# code generated from the vendored OpenD definitions are not ours to mark.
#
#   scripts/check-license-headers.sh         list files without the header, exit 1
#   scripts/check-license-headers.sh --fix   add it to those files
set -eu

cd "$(git rev-parse --show-toplevel)"

holder='Copyright (c) 2026 Oliver Sauer'
spdx='SPDX-License-Identifier: MIT'
fix=0
[ "${1:-}" = "--fix" ] && fix=1

missing=0
for f in $(git ls-files '*.go' '*.sh' '*.js'); do
	[ -f "$f" ] || continue
	case "$f" in
	testdata/* | */testdata/* | pkg/futu/internal/pb/*) continue ;;
	esac
	if head -n 5 "$f" | grep -q '^// Code generated .* DO NOT EDIT'; then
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
	*.sh) c='#' ;;
	*) c='//' ;;
	esac
	tmp=$(mktemp)
	awk -v c="$c" -v holder="$holder" -v spdx="$spdx" '
		function header() { print c " " holder; print c " " spdx; pending = 1 }
		NR == 1 && /^#!/ { print; header(); next }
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
