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
unset CANARY_GATE_LOCK_HOLDER MAKEFLAGS MFLAGS MAKELEVEL CHECK_DEPS GITHUB_ACTIONS
fail() {
	echo "with-gate-lock_test: $*" >&2
	exit 1
}

# The disk has as much free space as $tmp/free says, in kilobytes.
mkdir "$tmp/bin" "$tmp/cache"
cat >"$tmp/bin/df" <<EOF
#!/bin/sh
echo "Filesystem 1024-blocks Used Available Capacity Mounted on"
echo "/dev/disk 900000000 1 \$(cat "$tmp/free") 1% /"
EOF
chmod +x "$tmp/bin/df"
export PATH="$tmp/bin:$PATH" GOCACHE="$tmp/cache"
echo $((20 * 1024 * 1024)) >"$tmp/free"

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
echo "\$*" >"$tmp/args.\$1"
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

# check-static takes no lock, goes on after a failure, and runs exactly what
# check runs apart from the Go test legs.
: >"$tmp/legs"
make -s check-static LEG="$tmp/leg" >/dev/null 2>&1 || fail "make check-static failed with a stand-in leg"
[ "$(cat "$tmp/legs")" = "check-static unlocked" ] || fail "make check-static takes the gate lock: $(cat "$tmp/legs")"
grep -q ' -k ' "$tmp/args.check-static" || fail "make check-static stops at its first failure"
# The targets a gate handed its make: every plain word but the command itself.
targets() {
	tr ' ' '\n' <"$tmp/args.$1" | grep -E '^[a-z][a-z0-9-]*$' | grep -vxE 'make|check|check-static' | sort
}
test_legs=$(sed -n 's/^CHECK_TEST_LEGS = //p' Makefile | tr ' ' '\n')
[ -n "$test_legs" ] || fail "the Makefile names no CHECK_TEST_LEGS"
[ "$(targets check)" = "$({
	targets check-static
	echo "$test_legs"
} | sort)" ] || fail "make check-static is not make check without its test legs"

# Below 20 GB free no gate starts, and the refusal says what is free and how
# large Go's build cache is.
echo $((20 * 1024 * 1024 - 1)) >"$tmp/free"
for gate in check-fast check check-static; do
	: >"$tmp/legs"
	if make -s "$gate" LEG="$tmp/leg" >"$tmp/refusal" 2>&1; then
		fail "make $gate starts with 19 GB free"
	fi
	[ ! -s "$tmp/legs" ] || fail "make $gate ran a leg with 19 GB free"
	grep -q "19 GB free, a gate needs 20 GB; the Go build cache ($tmp/cache) holds [0-9]" "$tmp/refusal" ||
		fail "make $gate does not name the free space and the cache: $(cat "$tmp/refusal")"
done

echo "with-gate-lock test: OK"
