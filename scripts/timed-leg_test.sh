#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# A leg that leaves a process running must not hold up the make that ran it,
# and a make that is itself a leg must still share the job slots. Runs on a
# makefile of its own.

set -euo pipefail
cd "$(dirname "$0")/.."

leg=$PWD/scripts/timed-leg.sh
tmp=$(mktemp -d "${TMPDIR:-/tmp}/canary-timed-leg-test.XXXXXX")
cleanup() {
	[ ! -s "$tmp/left" ] || kill "$(cat "$tmp/left")" 2>/dev/null || true
	rm -rf "$tmp"
}
trap cleanup EXIT
# The makes below run their own job slots, not those of the gate around them.
unset MAKEFLAGS MFLAGS MAKELEVEL GATE_TIMING_FILE
fail() {
	echo "timed-leg_test: $*" >&2
	[ ! -s "$tmp/out" ] || sed 's/^/  /' "$tmp/out" >&2
	exit 1
}

# Targets one and two each pass only while the other runs beside them.
cat >"$tmp/Makefile" <<EOF
LEG = $leg
meet = touch $tmp/\$(1); for i in 1 2 3 4 5 6 7 8 9 10; do [ ! -e $tmp/\$(2) ] || exit 0; sleep 1; done; echo "\$(1) ran alone"; exit 1

fails: bad other
bad:
	@\$(LEG) bad sh -c 'sleep 40 >/dev/null 2>&1 & echo \$\$! >$tmp/left; exit 1'
other:
	@\$(LEG) other sleep 1

nested:
	@\$(LEG) nested \$(MAKE) -f $tmp/Makefile one two
one:
	@\$(LEG) one sh -c '\$(call meet,one,two)'
two:
	@\$(LEG) two sh -c '\$(call meet,two,one)'
EOF

# The leg fails and leaves a process behind: make ends with an error and names
# the leg while that process still runs.
SECONDS=0
status=0
make -j4 -f "$tmp/Makefile" fails >"$tmp/out" 2>&1 || status=$?
[ "$SECONDS" -lt 20 ] || fail "make waited ${SECONDS}s for a process its failed leg left running"
kill -0 "$(cat "$tmp/left")" 2>/dev/null || fail "the left process ended early, so nothing was proved"
[ "$status" -ne 0 ] || fail "make ended without an error"
grep -q '^leg bad .* exit 1$' "$tmp/out" || fail "the failing leg is not named"

# A make that runs as a leg keeps the job slots of the make around it.
make -j4 -f "$tmp/Makefile" nested >"$tmp/out" 2>&1 || fail "a make inside a leg lost its job slots"
! grep -qi jobserver "$tmp/out" || fail "a make inside a leg found no job slots"

echo "timed-leg test: OK"
