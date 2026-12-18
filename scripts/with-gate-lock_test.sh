#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# The gate lock: two gates at once run one after the other and the second
# names the first; a gate inside the gate runs at once; a holder that was
# killed, or interrupted with Ctrl-C, leaves the lock to the next gate at
# once; the command's exit status passes through.

set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/with-gate-lock.sh"
work=$(mktemp -d "${TMPDIR:-/tmp}/gate-lock-test.XXXXXX")
pids=
trap 'kill $pids 2>/dev/null || true; rm -rf "$work"' EXIT
fail() { printf 'with-gate-lock_test: %s\n' "$*" >&2; exit 1; }

# Its own lock, never the real one, and not inside the gate that runs this.
export CANARY_GATE_LOCK_FILE="$work/gate.lock"
unset CANARY_GATE_LOCK_HOLDER

# Serialized: B asks while A holds the lock, waits, names A, and starts
# only after A has finished.
"$script" first sh -c "echo A-start >>'$work/order'; sleep 2; echo A-end >>'$work/order'" 2>"$work/a.err" &
a=$!
pids="$pids $a"
for _ in $(seq 1 50); do [ -s "$work/order" ] && break; sleep 0.1; done
[ -s "$work/order" ] || fail 'the first gate never started'
"$script" second sh -c "echo B-start >>'$work/order'" 2>"$work/b.err"
wait "$a"
[ "$(tr '\n' ' ' <"$work/order")" = "A-start A-end B-start " ] || fail "two gates overlapped: $(tr '\n' ' ' <"$work/order")"
grep -q "second waits for first in .* (process $a, started " "$work/b.err" || fail "the waiting gate did not name the holder: $(cat "$work/b.err")"
[ ! -s "$work/a.err" ] || fail "the first gate waited: $(cat "$work/a.err")"

# Nested: a gate inside the gate runs at once instead of waiting on itself.
start=$(date +%s)
out=$("$script" test "$script" check sh -c 'echo nested-ran' 2>"$work/n.err")
[ "$out" = nested-ran ] || fail "the nested gate did not run: $out $(cat "$work/n.err")"
[ $(($(date +%s) - start)) -lt 5 ] || fail 'the nested gate waited'
[ ! -s "$work/n.err" ] || fail "the nested gate waited: $(cat "$work/n.err")"

# A dead holder: the holding shell is killed while its command still runs;
# the next gate takes the lock at once.
"$script" doomed sleep 30 &
d=$!
pids="$pids $d"
for _ in $(seq 1 50); do [ "$(head -n 1 "$CANARY_GATE_LOCK_FILE.holder" 2>/dev/null)" = "$d" ] && break; sleep 0.1; done
[ "$(head -n 1 "$CANARY_GATE_LOCK_FILE.holder")" = "$d" ] || fail 'the doomed gate never took the lock'
orphan=$(pgrep -P "$d" || true)
pids="$pids $orphan"
kill -9 "$d"
wait "$d" 2>/dev/null || true
start=$(date +%s)
"$script" next true 2>"$work/x.err"
[ $(($(date +%s) - start)) -lt 5 ] || fail "the next gate waited on a dead holder: $(cat "$work/x.err")"

# Ctrl-C: SIGINT to the gate's process group, as a terminal sends it, ends
# the gate and frees the lock. (A job started with & here inherits SIGINT
# ignored; the launcher restores it.)
perl -e '$SIG{INT} = "DEFAULT"; setpgrp(0, 0); exec @ARGV' "$script" interrupted sleep 30 &
i=$!
pids="$pids $i"
for _ in $(seq 1 50); do [ "$(head -n 1 "$CANARY_GATE_LOCK_FILE.holder" 2>/dev/null)" = "$i" ] && break; sleep 0.1; done
[ "$(head -n 1 "$CANARY_GATE_LOCK_FILE.holder")" = "$i" ] || fail 'the interrupted gate never took the lock'
kill -INT -- "-$i"
wait "$i" 2>/dev/null || true
start=$(date +%s)
"$script" next true 2>"$work/c.err"
[ $(($(date +%s) - start)) -lt 5 ] || fail "Ctrl-C left the lock held: $(cat "$work/c.err")"

# The command's status passes through.
set +e
"$script" failing sh -c 'exit 3' 2>/dev/null
status=$?
set -e
[ "$status" -eq 3 ] || fail "a failing gate exited $status, want 3"

echo 'with-gate-lock_test: ok'
