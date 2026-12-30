#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Run one full gate at a time on this machine, from any worktree.
#
#   scripts/with-gate-lock.sh TARGET COMMAND [ARGS...]
#
# Several sessions share this Mac, each in its own worktree. Two full gates
# side by side (load 31 on 14 cores) failed scenarios whose waits
# are timed, and neither session could see the other. `make check`, `make
# test` and `make test-sim` (the release body's tier run included) take this
# lock around their heavy part.
#
# - The lock is a file in the repository's common git directory, which every
#   worktree of it shares.
# - A second gate waits, as long as it takes, and says once who holds the
#   lock: worktree, target, process id and start time; then a line a minute.
# - The command runs with CANARY_GATE_LOCK_HOLDER set to this holder, so a
#   gate inside the gate (`make test` runs check, then the simulator tier)
#   runs at once instead of waiting on itself.
# - The mechanism is scripts/with-gateway-lock.sh's: this shell holds an
#   flock and runs the command with the descriptor closed. The kernel drops
#   the lock when this shell ends, however it ends (a finished gate, Ctrl-C,
#   a kill), and a process the gate leaves running cannot keep it. A holder
#   that died is never waited on.
#
# A gate that holds the lock does not start on a nearly full disk
# (scripts/gate-disk-check.sh).
#
# CANARY_GATE_LOCK_FILE names another lock file; only the script's own test
# sets it.

set -euo pipefail

if [[ $# -lt 2 ]]; then
	echo "usage: with-gate-lock.sh TARGET COMMAND [ARGS...]" >&2
	exit 2
fi
target=$1
shift

lock=${CANARY_GATE_LOCK_FILE:-}
if [[ -z "$lock" ]]; then
	common=$(git rev-parse --path-format=absolute --git-common-dir 2>/dev/null || true)
	lock=${common:-${TMPDIR:-/tmp}}/canary-gate.lock
fi
holder="$lock.holder"

# A gate inside the gate that holds the lock runs at once.
if [[ -n "${CANARY_GATE_LOCK_HOLDER:-}" && -f "$holder" ]] &&
	[[ "$(head -n 1 "$holder" 2>/dev/null)" == "$CANARY_GATE_LOCK_HOLDER" ]]; then
	exec "$@"
fi

exec 9>>"$lock"

perl -e '
    use Fcntl qw(:flock);
    my ($holder, $target) = @ARGV;
    open(my $fh, "<&=", 9) or die "with-gate-lock: cannot adopt fd 9: $!\n";
    exit 0 if flock($fh, LOCK_EX | LOCK_NB);
    my $who = "another gate";
    if (open(my $h, "<", $holder)) {
        my @l = <$h>;
        chomp @l;
        $who = "$l[2] in $l[1] (process $l[0], started $l[3])" if @l >= 4;
    }
    my $since = time;
    print STDERR "with-gate-lock: $target waits for $who; one full gate runs at a time\n";
    my $next_note = time + 60;
    until (flock($fh, LOCK_EX | LOCK_NB)) {
        if (time >= $next_note) {
            printf STDERR "with-gate-lock: %s still waiting (%ds)\n", $target, time - $since;
            $next_note = time + 60;
        }
        sleep 1;
    }
    printf STDERR "with-gate-lock: %s starts after waiting %ds\n", $target, time - $since;
' "$holder" "$target"

# Asked once the lock is held: the gate before this one may have filled the disk.
"${BASH_SOURCE[0]%/*}/gate-disk-check.sh"

# Line one is what a nested gate compares with CANARY_GATE_LOCK_HOLDER.
printf '%s\n%s\n%s\n%s\n' "$$" "$PWD" "$target" "$(date '+%Y-%m-%d %H:%M:%S %Z')" >"$holder"
CANARY_GATE_LOCK_HOLDER=$$ "$@" 9>&-
