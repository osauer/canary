#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Two gates never overlap, a dead holder is not waited on, and the everyday
# gates really take the lock. Runs on its own lock file with stand-in legs, so
# it neither waits for a real gate nor holds one up.

set -euo pipefail
cd "$(dirname "$0")/.."

tmp=$(mktemp -d "${TMPDIR:-/tmp}/canary-gate-lock-test.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
export CANARY_GATE_LOCK_FILE="$tmp/lock"
unset CANARY_GATE_LOCK_HOLDER MAKEFLAGS MFLAGS MAKELEVEL
fail() {
	echo "with-gate-lock_test: $*" >&2
	exit 1
}

# Two at once: the second starts only after the first has ended.
step="echo start >>'$tmp/order'; sleep 1; echo end >>'$tmp/order'"
./scripts/with-gate-lock.sh one sh -c "$step" 2>/dev/null &
./scripts/with-gate-lock.sh two sh -c "$step" 2>/dev/null &
wait
[ "$(tr '\n' ' ' <"$tmp/order")" = "start end start end " ] ||
	fail "two gates overlapped: $(tr '\n' ' ' <"$tmp/order")"

# A killed holder frees the lock.
./scripts/with-gate-lock.sh dead sh -c 'echo $$ >"$1"; exec sleep 30' leg "$tmp/child" 2>/dev/null &
holder=$!
until [ -s "$tmp/child" ]; do sleep 0.1; done
kill -9 "$holder"
wait "$holder" 2>/dev/null || true
SECONDS=0
./scripts/with-gate-lock.sh next true 2>/dev/null
[ "$SECONDS" -lt 10 ] || fail "waited ${SECONDS}s for a dead holder"
kill "$(cat "$tmp/child")" 2>/dev/null || true

# Each everyday gate runs its legs under the lock. The stand-in leg records
# the holder instead of running anything.
cat >"$tmp/leg" <<EOF
#!/bin/sh
echo "\$1 \${CANARY_GATE_LOCK_HOLDER:-unlocked}" >>"$tmp/legs"
EOF
chmod +x "$tmp/leg"
for gate in check-fast check; do
	: >"$tmp/legs"
	make -s "$gate" LEG="$tmp/leg" >/dev/null 2>&1 || fail "make $gate failed with stand-in legs"
	grep -q "^$gate " "$tmp/legs" || fail "make $gate ran no leg"
	! grep -q unlocked "$tmp/legs" || fail "make $gate runs outside the lock: $(cat "$tmp/legs")"
	[ "$(awk '{print $2}' "$tmp/legs" | sort -u | wc -l)" -eq 1 ] ||
		fail "make $gate gives the lock up between its steps: $(tr '\n' ';' <"$tmp/legs")"
done

echo "with-gate-lock test: OK"
