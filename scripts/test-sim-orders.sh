#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Compare what two source trees send the simulated broker: every order and
# cancel of every simulator scenario, as the broker's parser reads it.
#
#   scripts/test-sim-orders.sh <old tree> <new tree>
#
# A change that must not alter the order path shows no difference here.
# Scenarios race the clock in places, so the old tree runs twice, and only a
# scenario whose two old transcripts agree is judged; the others are named,
# never passed over in silence.

set -euo pipefail
[ $# = 2 ] || { echo "usage: $0 <old tree> <new tree>" >&2; exit 2; }
old=$(cd "$1" && pwd) new=$(cd "$2" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/canary-sim-orders.XXXXXX")
run() {
	mkdir "$work/$2"
	(cd "$1" && CANARY_TEST_SIM_ORDERS="$work/$2" ./scripts/with-gate-lock.sh test-sim ./scripts/test-sim.sh) >"$work/$2.log" 2>&1 ||
		{ echo "test-sim-orders: the tier failed in $1; see $work/$2.log" >&2; exit 1; }
}
run "$old" old1
run "$old" old2
run "$new" new

judged=0 unstable=() differ=()
while IFS= read -r f; do
	[ -s "$work/old1/$f" ] || [ -s "$work/new/$f" ] || continue
	if ! cmp -s "$work/old1/$f" "$work/old2/$f"; then
		if cmp -s "$work/old1/$f" "$work/new/$f" || cmp -s "$work/old2/$f" "$work/new/$f"; then
			judged=$((judged + 1))
		else
			unstable+=("$f")
		fi
	elif cmp -s "$work/old1/$f" "$work/new/$f"; then
		judged=$((judged + 1))
	else
		differ+=("$f")
	fi
done < <(cd "$work" && ls old1 old2 new | grep '^Test' | sort -u)
[ ${#unstable[@]} = 0 ] || printf 'test-sim-orders: differs between two runs of the old tree, compare by hand: %s\n' "${unstable[@]}"
if [ ${#differ[@]} != 0 ]; then
	printf 'test-sim-orders: DIFFERENT %s\n' "${differ[@]}"
	diff "$work/old1/${differ[0]}" "$work/new/${differ[0]}" | cut -c1-600 | head -20 || true
	exit 1
fi
[ "$judged" -gt 0 ] || { echo "test-sim-orders: no scenario sent an order; the transcript is broken" >&2; exit 1; }
echo "test-sim-orders: OK · $judged scenarios send the same orders · ${#unstable[@]} to compare by hand · transcripts $work"
