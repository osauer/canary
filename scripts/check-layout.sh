#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# The repository layout contract.
#
#   scripts/check-layout.sh layout   the root holds exactly the entries in
#                                    scripts/layout/root.tsv; the public Go
#                                    packages and commands are exactly those
#                                    in scripts/layout/public.tsv; no Go file
#                                    sits under scripts/
#   scripts/check-layout.sh pinned   every path in scripts/layout/pinned.tsv
#                                    is tracked, and every path#anchor entry's
#                                    Markdown page still has that heading, by
#                                    the id the site generator gives it
#   scripts/check-layout.sh moved    the Makefile and the CI workflows name
#                                    no path under the place it held before
#                                    scripts/layout/moves.tsv moved it; no
#                                    Markdown check reads those files, and a
#                                    stale path there fails only where the
#                                    target runs (2026-12-19: the hosted app
#                                    render job)
#
# All read the index (`git ls-files`), so a staged move counts before it is
# committed. Run from anywhere inside the repository.

set -euo pipefail

mode="${1:-}"
case "$mode" in
layout | pinned | moved) ;;
*)
	echo "usage: scripts/check-layout.sh layout|pinned|moved" >&2
	exit 2
	;;
esac

cd "$(git rev-parse --show-toplevel)"

# entries prints the first column of a list file, without comments.
entries() {
	awk -F '\t' '/^#/ || NF == 0 { next } { print $1 }' "$1"
}

# tracked prints every tracked path that is still on disk.
tracked() {
	git ls-files | while IFS= read -r f; do
		[ -e "$f" ] && printf '%s\n' "$f"
	done
}

if [ "$mode" = pinned ]; then
	# A pinned path is tracked when it is a tracked file or a directory
	# holding one.
	report="$(awk -F '\t' '
		NR == FNR { if ($0 ~ /^#/ || NF == 0) next; p = $1; sub(/#.*/, "", p); order[++n] = p; next }
		{ for (i = 1; i <= n; i++) if ($0 == order[i] || index($0, order[i] "/") == 1) seen[i] = 1 }
		END {
			missing = 0
			for (i = 1; i <= n; i++) if (!seen[i]) { print "pinned path missing: " order[i]; missing++ }
			print missing " " n
		}
	' scripts/layout/pinned.tsv <(tracked))"
	summary="$(printf '%s\n' "$report" | tail -n 1)"
	missing="${summary% *}"
	count="${summary#* }"
	if [ "$missing" -gt 0 ]; then
		printf '%s\n' "$report" | sed '$d' >&2
		echo "layout pinned: $missing of $count pinned paths are not tracked; outside parties name them, so they never move" >&2
		exit 1
	fi
	# A pinned heading: ask the site generator (tools/docs-html)
	# for the ids it gives the page, so this check and the built page
	# cannot disagree about a heading's anchor.
	generator="$(cd "$(dirname "$0")/.." && pwd)/tools/docs-html"
	anchors=0
	bad=0
	while IFS= read -r entry; do
		case "$entry" in
		*'#'*) ;;
		*) continue ;;
		esac
		anchors=$((anchors + 1))
		page="${entry%%#*}"
		anchor="${entry#*#}"
		if ! ids="$(go -C "$generator" run . -anchors "$PWD/$page" 2>&1)"; then
			echo "pinned heading unreadable: $entry: $ids" >&2
			bad=$((bad + 1))
			continue
		fi
		if ! grep -qxF -- "$anchor" <<<"$ids"; then
			echo "pinned heading missing: $entry; $page has no heading with that id, and links to it now land at the top of the page" >&2
			bad=$((bad + 1))
		fi
	done < <(entries scripts/layout/pinned.tsv)
	if [ "$bad" -gt 0 ]; then
		echo "layout pinned: $bad of $anchors pinned headings are gone; outside parties link them, so they never change" >&2
		exit 1
	fi
	echo "layout pinned: all $count pinned paths are tracked and all $anchors pinned headings are present"
	exit 0
fi

if [ "$mode" = moved ]; then
	# An old place counts when it is a moved file or the directory of one,
	# has at least two components, and is no longer tracked.
	olds="$(awk -F '\t' '/^#/ || NF == 0 { next } { print $1; d = $1; sub(/\/[^\/]*$/, "", d); if (d != $1) print d }' scripts/layout/moves.tsv |
		grep / | sort -u | while IFS= read -r old; do
			[ -z "$(git ls-files -- "$old" | head -n 1)" ] && printf '%s\n' "$old"
		done || true)"
	build_files="$(git ls-files -- Makefile '.github/workflows/*.yml' '.github/workflows/*.yaml')"
	bad=0
	checked=0
	while IFS= read -r old; do
		[ -n "$old" ] || continue
		checked=$((checked + 1))
		escaped="$(printf '%s' "$old" | sed 's/[][\.*^$+?(){}|]/\\&/g')"
		# A whole path token: not the tail of a longer path, except after a
		# make variable such as $(CURDIR)/ or after ./, which stand for a
		# checkout's root.
		pattern="(^|[^A-Za-z0-9_./-]|\\\$\\((CURDIR|[A-Z_]*SOURCE_DIR)\\)/|(^|[^A-Za-z0-9_./-])\\./)${escaped}([^A-Za-z0-9_-]|\$)"
		while IFS= read -r file; do
			[ -n "$file" ] || continue
			if hits="$(grep -nE -- "$pattern" "$file")"; then
				printf '%s\n' "$hits" | sed "s|^|moved path named: $old in $file:|" >&2
				bad=$((bad + 1))
			fi
		done <<<"$build_files"
	done <<<"$olds"
	if [ "$bad" -gt 0 ]; then
		echo "layout moved: $bad old paths are still named in the Makefile or the CI workflows; scripts/layout/moves.tsv says where each went" >&2
		exit 1
	fi
	echo "layout moved: the Makefile and the CI workflows name none of $checked old paths"
	exit 0
fi

fail=0
files="$(tracked)"

# Clause 1: the root.
root_have="$(printf '%s\n' "$files" | cut -d/ -f1 | sort -u)"
root_want="$(entries scripts/layout/root.tsv | sort -u)"
extra="$(comm -23 <(printf '%s\n' "$root_have") <(printf '%s\n' "$root_want"))"
absent="$(comm -13 <(printf '%s\n' "$root_have") <(printf '%s\n' "$root_want"))"
have_n=$(printf '%s\n' "$root_have" | grep -c .)
want_n=$(printf '%s\n' "$root_want" | grep -c .)
if [ -n "$extra$absent" ]; then
	fail=1
	extra_n=$(printf '%s' "$extra" | grep -c . || true)
	absent_n=$(printf '%s' "$absent" | grep -c . || true)
	echo "layout root: $have_n tracked root entries against $want_n allowed ($extra_n not allowed, $absent_n allowed but absent)" >&2
	[ -z "$extra" ] || printf '  not allowed: %s\n' $extra >&2
	[ -z "$absent" ] || printf '  absent: %s\n' $absent >&2
else
	echo "layout root: $have_n tracked root entries, as allowed"
fi

# Clause 2: the public Go surface. Go files of nested modules (a directory
# with its own go.mod) and of testdata are not part of the module; test
# files do not make a package importable.
nested="$(printf '%s\n' "$files" | grep -E '(^|/)go\.mod$' | grep -v '^go\.mod$' | sed 's#/go\.mod$##' || true)"
go_files="$(printf '%s\n' "$files" | grep -E '\.go$' | grep -v '_test\.go$' | grep -Ev '(^|/)testdata/' | grep -Ev '(^|/)internal(/|$)' || true)"
if [ -n "$nested" ]; then
	go_files="$(awk '
		NR == FNR { mods[++n] = $0; next }
		{ for (i = 1; i <= n; i++) if (index($0, mods[i] "/") == 1) next; print }
	' <(printf '%s\n' "$nested") <(printf '%s\n' "$go_files"))"
fi
surface=""
while IFS= read -r f; do
	[ -n "$f" ] || continue
	name="$(awk '/^package [A-Za-z_][A-Za-z0-9_]*/ { print $2; exit }' "$f")"
	dir="$(dirname "$f")"
	[ "$dir" != . ] || dir="(module root)"
	kind=package
	[ "$name" = main ] && kind=command
	surface="$surface$kind	$dir"$'\n'
done <<<"$go_files"
surface="$(printf '%s' "$surface" | sort -u)"
for kind in package command; do
	have="$(printf '%s\n' "$surface" | awk -F '\t' -v k="$kind" '$1 == k { print $2 }' | sort -u)"
	want="$(awk -F '\t' -v k="$kind" '/^#/ || NF == 0 { next } $1 == k { print $2 }' scripts/layout/public.tsv | sort -u)"
	extra="$(comm -23 <(printf '%s\n' "$have") <(printf '%s\n' "$want") | grep . || true)"
	absent="$(comm -13 <(printf '%s\n' "$have") <(printf '%s\n' "$want") | grep . || true)"
	label="public packages"
	[ "$kind" = command ] && label="commands outside internal/"
	have_n=$(printf '%s' "$have" | grep -c . || true)
	want_n=$(printf '%s' "$want" | grep -c . || true)
	if [ -n "$extra$absent" ]; then
		fail=1
		extra_n=$(printf '%s' "$extra" | grep -c . || true)
		absent_n=$(printf '%s' "$absent" | grep -c . || true)
		echo "layout $kind: $have_n $label against $want_n allowed ($extra_n not allowed, $absent_n allowed but absent)" >&2
		[ -z "$extra" ] || printf '  not allowed: %s\n' $extra >&2
		[ -z "$absent" ] || printf '  absent: %s\n' $absent >&2
	else
		echo "layout $kind: $have_n $label, as allowed"
	fi
done

# Clause 3: scripts/ holds no Go.
script_go="$(printf '%s\n' "$files" | grep -E '^scripts/.*\.go$' || true)"
if [ -n "$script_go" ]; then
	fail=1
	n=$(printf '%s\n' "$script_go" | grep -c .)
	dirs=$(printf '%s\n' "$script_go" | xargs -n1 dirname | sort -u)
	echo "layout scripts: $n Go files under scripts/ in $(printf '%s\n' "$dirs" | grep -c .) directories; Go commands belong under internal/cmd/, Go modules under tools/" >&2
	printf '  %s\n' $dirs >&2
else
	echo "layout scripts: no Go files under scripts/"
fi

exit "$fail"
