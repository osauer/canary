#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# with-gateway-lock.sh — serialize live gateway tests across processes.
# Integration suites, wire smoke, and release smokes each spawn daemons against
# the same local TWS/IB Gateway session and would collide on client IDs if run
# side by side.
#   IBKR_GATEWAY_LOCK_FILE — lock path (default $TMPDIR/ibkr-gateway.lock)
#   IBKR_GATEWAY_LOCK_WAIT — wait budget in seconds (default 900, sized for a
#                            worst-case off-hours release smoke)
#
# Perl acquires flock(2) on fd 9, an open file description the shell already
# holds. Perl exiting does NOT release the lock, and background children that
# inherit fd 9 are closed or reaped by the caller so nothing holds the lock
# after the gate finishes. The lock lifetime is exactly the wrapped command's
# process lifetime (`exec "$@"`).
set -euo pipefail

if [[ $# -lt 1 ]]; then
    echo "usage: with-gateway-lock.sh <command> [args...]" >&2
    exit 2
fi

LOCKFILE="${IBKR_GATEWAY_LOCK_FILE:-${TMPDIR:-/tmp}/ibkr-gateway.lock}"
WAIT="${IBKR_GATEWAY_LOCK_WAIT:-900}"
if [[ ! "$WAIT" =~ ^[0-9]+$ ]]; then
    echo "with-gateway-lock: invalid IBKR_GATEWAY_LOCK_WAIT: $WAIT" >&2
    exit 2
fi

exec 9>>"$LOCKFILE"

perl -e '
    use Fcntl qw(:flock);
    my ($timeout, $lockfile) = @ARGV;
    open(my $fh, "<&=", 9) or die "with-gateway-lock: cannot adopt fd 9: $!\n";
    exit 0 if flock($fh, LOCK_EX | LOCK_NB);
    print STDERR "with-gateway-lock: gateway busy (another session holds $lockfile); waiting up to ${timeout}s...\n";
    my $deadline = time + $timeout;
    my $next_note = time + 30;
    until (flock($fh, LOCK_EX | LOCK_NB)) {
        die "with-gateway-lock: timed out after ${timeout}s waiting for $lockfile\n"
            if time >= $deadline;
        if (time >= $next_note) {
            printf STDERR "with-gateway-lock: still waiting for %s (%ds left)\n",
                $lockfile, $deadline - time;
            $next_note = time + 30;
        }
        sleep 1;
    }
    print STDERR "with-gateway-lock: lock acquired, continuing\n";
' "$WAIT" "$LOCKFILE"

"$@" 9>&-
