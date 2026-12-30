#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Run the TWS simulator scenarios (make test-sim) as side-by-side copies of
# one test binary.
#
#   scripts/test-sim.sh [RUN_REGEX]
#
# TEST_SIM_RACE=1 builds the binary with the race detector (make
# test-sim-race). A data race fails the scenario it happened in.
#
# The binary is built once; TEST_SIM_JOBS copies of it walk the scenarios,
# and each scenario runs in the first copy that reaches it (the claim in
# requireSimTier, CANARY_TEST_SIM_CLAIMS). A scenario mostly waits on its
# daemon, so copies overlap waits rather than compete for cores; they run
# under nice, beside the live daemon. A daemon's start is the exception, it
# computes: copies started all at once took most of the machine for the first
# quarter of a minute, and the product's own time limits (three seconds for
# the account's base currency) run out in a daemon that gets no core. So the
# copies start one after another, and the machine's cores decide how many run and how fast
# they follow. A failing copy's log is printed whole;
# on success the slowest scenarios are listed. Every copy's verbose log is
# kept in the work directory the last line names. The run fails when a copy
# fails or when a listed scenario ran in no copy.

set -euo pipefail
cd "$(dirname "$0")/.."
run=${1:-^TestSimulatedTWS}
race=${TEST_SIM_RACE:-}
# A race-built daemon needs several times the memory and the time, so fewer
# copies run side by side.
cores=$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4)
most=$([ -n "$race" ] && echo 12 || echo 32)
jobs=${TEST_SIM_JOBS:-$((cores * 5 / 2 < most ? cores * 5 / 2 : most))}
cpus=${TEST_SIM_CPUS:-2}
# Seconds between two copies' starts. A start costs about four core-seconds,
# so the starts take about half the machine.
apart=$(awk -v cores="$cores" 'BEGIN { printf "%.2f", 8 / cores }')

work=$(mktemp -d "${TMPDIR:-/tmp}/canary-test-sim.XXXXXX")
pids=
trap 'kill $pids 2>/dev/null || true; rm -f "$work/daemon.test"' EXIT
trap 'exit 130' INT TERM
started=$(date +%s)

mkdir "$work/claims"
go test -c ${race:+-race} -tags trading -o "$work/daemon.test" ./internal/daemon
listed=$(cd internal/daemon && "$work/daemon.test" -test.list "$run" | grep '^Test' || true)

for i in $(seq 1 "$jobs"); do
	[ "$i" = 1 ] || sleep "$apart"
	(
		rc=0
		cd internal/daemon
		CANARY_TEST_SIM=1 CANARY_TEST_SIM_CLAIMS="$work/claims" GOMAXPROCS=$cpus \
			nice "$work/daemon.test" -test.run "$run" -test.count 1 -test.timeout 60m -test.v \
			>"$work/log.$i" 2>&1 || rc=$?
		echo "$rc" >"$work/rc.$i"
	) &
	pids="$pids $!"
done
wait

failed=0
for i in $(seq 1 "$jobs"); do
	if [ "$(cat "$work/rc.$i" 2>/dev/null || echo 1)" != 0 ]; then
		echo "=== copy $i of $jobs failed"
		cat "$work/log.$i"
		failed=$((failed + 1))
	fi
done

# A scenario is claimed whole, or subtest by subtest ("/" as "__").
ran=0
for name in $listed; do
	if [ -e "$work/claims/$name" ] || compgen -G "$work/claims/${name}__*" >/dev/null; then
		ran=$((ran + 1))
	else
		echo "test-sim: $name ran in no copy"
		failed=$((failed + 1))
	fi
done
[ "$ran" -gt 0 ] || { echo "test-sim: no scenario ran"; failed=$((failed + 1)); }
echo "slowest scenarios:"
# awk reads to the end: head would close the pipe on sort, and under pipefail
# a long run's SIGPIPE would end the script before its verdict.
cat "$work"/log.* | grep -E '^--- (PASS|FAIL): ' | awk '{gsub(/[()s]/, "", $4); print $4, $2, $3}' | sort -rn | awk 'NR <= 10' |
	awk '{printf "  %7.1fs %s %s\n", $1, $2, $3}'
elapsed=$(($(date +%s) - started))
if [ "$failed" -gt 0 ]; then
	cat "$work"/log.* | grep -E '^ *--- FAIL' || true
	races=$(cat "$work"/log.* | grep -c 'WARNING: DATA RACE' || true)
	[ -z "$race" ] || echo "test-sim: $races data race reports"
	echo "test-sim: FAIL · $ran scenarios · $jobs at a time · ${elapsed}s · logs $work"
	exit 1
fi
echo "test-sim: PASS${race:+ under the race detector} · $ran scenarios · $jobs at a time · ${elapsed}s · logs $work"
