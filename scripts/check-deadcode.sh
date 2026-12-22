#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Fail when a function no shipped command reaches sits outside a test file. A
# test of such a function proves nothing about the product: the CLI once kept a
# second status verdict that only its own tests called.
#
# A function counts when it is unreachable in every build Canary ships (macOS
# and Linux, standard and trading). Exported API under pkg/ has callers outside
# this repository and is not judged. scripts/deadcode-allow.txt lists the
# exceptions; an entry that no longer applies fails too, so the list only
# shrinks unless someone argues for a line.

set -euo pipefail

cd "$(dirname "$0")/.."
allow=scripts/deadcode-allow.txt
dir=$(mktemp -d "${TMPDIR:-/tmp}/canary-deadcode.XXXXXX")
trap 'rm -rf "$dir"' EXIT HUP INT TERM

tool=$(GOWORK=off go -C tools tool -n deadcode)
pids=()
for goos in darwin linux; do
	for tags in "" trading; do
		out="$dir/$goos-${tags:-standard}"
		(
			pkgs=$(GOOS=$goos ./scripts/go-tracked-packages.sh -tags "$tags" ./...)
			# shellcheck disable=SC2086 # one argument per package
			GOOS=$goos CGO_ENABLED=0 "$tool" -tags "$tags" \
				-f '{{range .Funcs}}{{println .Position.File .Name}}{{end}}' $pkgs >"$out.raw"
			grep -E '^(internal|cmd)/|^pkg/ibkr/[^/]+ ([^ ]*\.)?[a-z][A-Za-z0-9_]*$' "$out.raw" |
				grep -v '^$' | sort -u >"$out"
		) &
		pids+=($!)
	done
done
for pid in "${pids[@]}"; do wait "$pid"; done

cp "$dir/darwin-standard" "$dir/dead"
for other in darwin-trading linux-standard linux-trading; do
	comm -12 "$dir/dead" "$dir/$other" >"$dir/next"
	mv "$dir/next" "$dir/dead"
done
sed -e 's/[[:space:]]*#.*$//' -e '/^$/d' "$allow" | sort -u >"$dir/allowed"

new=$(comm -23 "$dir/dead" "$dir/allowed")
stale=$(comm -13 "$dir/dead" "$dir/allowed")
if [ -n "$new" ]; then
	echo "deadcode-check: no shipped command reaches these functions:" >&2
	printf '%s\n' "$new" | sed 's/^/  /' >&2
	echo "Delete them, or move what only tests call into a _test.go file." >&2
fi
if [ -n "$stale" ]; then
	echo "deadcode-check: these lines of $allow no longer apply; remove them:" >&2
	printf '%s\n' "$stale" | sed 's/^/  /' >&2
fi
[ -z "$new$stale" ] || exit 1
echo "deadcode-check: OK ($(wc -l <"$dir/allowed" | tr -d ' ') listed exceptions)"
