#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Compare what two source trees send the simulated broker: every order and
# cancel of every simulator scenario, as the broker's parser reads it.
#
#   scripts/test-sim-orders.sh <old tree> <new tree>
#
# A change that must not alter the order path shows no difference here. Some
# scenarios depend on the time of day or race the clock, so the new tree runs
# between two runs of the old one, and a scenario that differs runs again,
# old and new in turn: it passes when the old tree sends what the new one
# sent. One that never does is a difference.

set -euo pipefail
[ $# = 2 ] || { echo "usage: $0 <old tree> <new tree>" >&2; exit 2; }
old=$(cd "$1" && pwd) new=$(cd "$2" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/canary-sim-orders.XXXXXX")
run() { # <tree> <name> [scenario regex]
	mkdir "$work/$2"
	(cd "$1" && CANARY_TEST_SIM_ORDERS="$work/$2" ./scripts/with-gate-lock.sh test-sim ./scripts/test-sim.sh ${3:+"$3"}) >"$work/$2.log" 2>&1 ||
		{ echo "test-sim-orders: the tier failed in $1; see $work/$2.log" >&2; exit 1; }
}
# seen <new file> <old run>...: whether an old run sent the same
seen() {
	local new=$1 f=${1##*/}
	shift
	for o in "$@"; do cmp -s "$work/$o/$f" "$new" && return 0; done
	return 1
}
run "$old" old1
run "$new" new
run "$old" old2

judged=0 again=() differ=()
while IFS= read -r f; do
	[ -s "$work/old1/$f" ] || [ -s "$work/new/$f" ] || continue
	judged=$((judged + 1))
	seen "$work/new/$f" old1 old2 || again+=("$f")
done < <(cd "$work" && ls old1 old2 new | grep '^Test' | sort -u)
[ "$judged" -gt 0 ] || { echo "test-sim-orders: no scenario sent an order; the transcript is broken" >&2; exit 1; }

olds=(old1 old2)
if [ ${#again[@]} != 0 ]; then
	regex="^($(printf '%s\n' "${again[@]}" | sed 's/__.*//' | sort -u | paste -sd'|' -))\$"
	for i in 1 2 3 4 5 6; do
		run "$old" "again-old$i" "$regex"
		run "$new" "again-new$i" "$regex"
		olds+=("again-old$i")
	done
	for f in "${again[@]}"; do
		for n in new again-new1 again-new2 again-new3 again-new4 again-new5 again-new6; do
			seen "$work/$n/$f" "${olds[@]}" || { differ+=("$f"); break; }
		done
	done
fi
if [ ${#differ[@]} != 0 ]; then
	printf 'test-sim-orders: DIFFERENT %s\n' "${differ[@]}"
	diff "$work/old1/${differ[0]}" "$work/new/${differ[0]}" | cut -c1-900 | head -20 || true
	echo "transcripts $work"
	exit 1
fi
echo "test-sim-orders: OK · $judged scenarios send the same orders · ${#again[@]} varied and were run again · transcripts $work"
