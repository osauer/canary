#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# The order path, as far as the TWS simulator tier (make test-sim) proves it:
# every package the daemon's trading build links, and the simulator and
# harness that judge it. The list is read from the build, not kept by hand:
# a rule, a mandate verdict or a wire decoder decides an order as much as the
# file that sends it, and a hand-kept list of file names misses the next one.
#
#   scripts/test-sim-scope.sh changed   print the order-path files this change
#                                       touches; exit 1 when it touches none
#   scripts/test-sim-scope.sh parts     print the directories of the packages
#                                       the daemon links
#   scripts/test-sim-scope.sh check     fail when a file that sends the broker
#                                       an order, a cancel, a staging or a
#                                       WhatIf lies outside the scope
#
# A change is what differs from the merge base with local main (the source
# of truth; never origin), uncommitted and untracked files included. On main
# itself that would be nothing, so there it is what the last release tag
# lacks: commits that landed one by one are proven together. Without
# a local main, as in a shallow CI clone, only uncommitted files count.
# `make check` runs the tier when `changed` finds a file and runs `check`
# always. When the daemon's packages cannot be listed (a tree that does not
# build), every change is in scope.

set -euo pipefail
cd "$(dirname "$0")/.."

# The directories of the module's packages in the daemon's trading build,
# one per line between newlines; empty when the build cannot be listed.
linked=$(go list -deps -tags trading -f '{{if and (not .Standard) .Module}}{{if .Module.Main}}{{.Dir}}{{end}}{{end}}' ./internal/daemon 2>/dev/null |
	sed "s|^$PWD/||" | sort -u) || linked=
case "$linked" in *internal/daemon*) ;; *) linked= ;; esac

# Narrow the simulator trigger to actual order, broker, risk, mandate, core,
# rpc, and daemon order/store/quote surfaces rather than unrelated packages
# transitively linked by the daemon (wording, earningsdates, macrosource, etc.).
in_scope() {
	case "$1" in
	pkg/ibkr/twssim/* | cmd/canary-sim/* | scripts/test-sim.sh | scripts/test-sim-scope.sh | internal/daemon/twssim_*) return 0 ;;
	go.mod | go.sum) return 0 ;;
	*_test.go | */testdata/*) return 1 ;;
	internal/daemon/orderbook/* | internal/daemon/orderprice/* | internal/daemon/reduction/* | \
	internal/daemon/optionexit/* | internal/daemon/optionroll/* | internal/daemon/mandatebook/* | \
	internal/daemon/mandatecut/* | internal/daemon/premiumbudget/* | internal/daemon/proposallog/* | \
	internal/daemon/proposalrow/* | internal/daemon/policyfiles/* | internal/daemon/corestore/* | \
	internal/daemon/reconcile/* | internal/daemon/leveling/* | internal/daemon/holdings/* | \
	internal/daemon/quotes/* | internal/risk/* | internal/mandate/* | internal/core/* | \
	internal/rpc/* | internal/broker/* | pkg/ibkr/*) return 0 ;;
	internal/daemon/*)
		# Only direct files in internal/daemon root, not unrelated subpackages.
		case "$1" in
		internal/daemon/*/*) return 1 ;;
		*) return 0 ;;
		esac
		;;
	esac
	[ -n "$linked" ] || return 0
	return 1
}

# A broker write: a call that places, cancels, stages or previews an order.
writes='\.(Submit(Paper)?Order|Cancel(Paper)?Order|StageOrder|PlaceOrder|PreviewOrderWhatIf)[A-Za-z]*\('

case "${1:-}" in
changed)
	base=$(git merge-base HEAD main 2>/dev/null) || base=HEAD
	# main, or a detached checkout of one of its commits (an install tree)
	if [ "$base" = "$(git rev-parse HEAD)" ] && [ "$(git symbolic-ref -q --short HEAD || echo main)" = main ]; then
		base=$(git describe --tags --abbrev=0 --match 'v[0-9]*' HEAD 2>/dev/null) || base=HEAD
	fi
	hits=$({ git diff --name-only "$base" --; git ls-files --others --exclude-standard; } | sort -u |
		while IFS= read -r f; do if in_scope "$f"; then printf '%s\n' "$f"; fi; done)
	[ -n "$hits" ] || exit 1
	echo "$hits"
	;;
parts)
	[ -n "$linked" ] || { echo "test-sim-scope: the daemon's packages cannot be listed; every change is in scope" >&2; exit 1; }
	printf '%s\n' "$linked"
	;;
check)
	[ -n "$linked" ] || { echo "test-sim-scope: the daemon's packages cannot be listed (go list -deps -tags trading ./internal/daemon)" >&2; exit 1; }
	writers=$(git ls-files --cached --others --exclude-standard -- '*.go' | grep -vE '_test\.go$|/testdata/' |
		while IFS= read -r f; do [ -e "$f" ] && printf '%s\n' "$f"; done |
		xargs grep -lE "$writes" || true)
	[ -n "$writers" ] || { echo "test-sim-scope: no file sends the broker anything; the write pattern is wrong" >&2; exit 1; }
	outside=
	for f in $writers; do in_scope "$f" || outside="$outside $f"; done
	if [ -n "$outside" ]; then
		echo "test-sim-scope: these files send the broker orders from a package the daemon does not link, so make check never runs the simulator tier for them:" >&2
		printf '  %s\n' $outside >&2
		echo "send the order from the daemon, or add the file to in_scope in scripts/test-sim-scope.sh" >&2
		exit 1
	fi
	;;
*)
	echo "usage: $0 changed|parts|check" >&2
	exit 2
	;;
esac
