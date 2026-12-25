#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# The order path, as far as the TWS simulator tier (make test-sim) proves it:
# what Canary sends the broker, the daemon code that decides it, and the
# simulator and harness that judge it.
#
#   scripts/test-sim-scope.sh changed   print the order-path files this change
#                                       touches; exit 1 when it touches none
#   scripts/test-sim-scope.sh parts     print the parts of internal/daemon the
#                                       order path imports, whose files count too
#   scripts/test-sim-scope.sh check     fail when a file that sends the broker
#                                       an order, a cancel, a staging or a
#                                       WhatIf lies outside the scope
#
# A change is what differs from the merge base with local main (the source
# of truth; never origin), uncommitted and untracked files included. Without
# a local main, as in a shallow CI clone, only uncommitted files count.
# `make check` runs the tier when `changed` finds a file and runs `check`
# always, so a new file on the write path cannot fall outside the scope
# unnoticed (as trading-package-scope-check does for the trading matrix).

set -euo pipefail
cd "$(dirname "$0")/.."

in_scope() {
	case "$1" in
	pkg/ibkr/twssim/* | cmd/canary-sim/* | scripts/test-sim.sh | scripts/test-sim-scope.sh) ;;
	internal/marketcal/simulated.go | internal/daemon/simulation.go | internal/daemon/twssim_*) ;;
	pkg/ibkr/place_order_proto.go | pkg/ibkr/order_*.go | pkg/ibkr/stage_order.go | pkg/ibkr/stock_entry_stop.go | pkg/ibkr/tws_control.go) ;;
	pkg/ibkr/connector.go | pkg/ibkr/connection.go | pkg/ibkr/connection_wire.go | pkg/ibkr/connection_ids.go) ;;
	internal/daemon/order_* | internal/daemon/orderbook/* | internal/daemon/*_trading.go | internal/daemon/*executor*) ;;
	internal/daemon/proposal_* | internal/daemon/owner_* | internal/daemon/stock_entry_stop*) ;;
	internal/daemon/*_order.go | internal/daemon/*_orders.go | internal/daemon/desk_execution*) ;;
	internal/daemon/protective_* | internal/daemon/mandate_cut_step* | internal/daemon/reduce.go | internal/daemon/reduce_hedge.go | internal/daemon/index_hedge_*) ;;
	internal/daemon/request_stop.go | internal/daemon/strategy_placement.go | internal/daemon/tws_order_control.go) ;;
	*) return 1 ;;
	esac
}

# Parts of the daemon an order-path file imports decide with it, so their
# files are in scope too, directly or through another part.
scope_parts() {
	local files parts next p
	files=$(git ls-files --cached --others --exclude-standard -- 'internal/daemon/*.go' | grep -v '_test\.go$' |
		while IFS= read -r f; do if [ -e "$f" ] && in_scope "$f"; then printf '%s\n' "$f"; fi; done)
	parts=$(part_imports $files)
	while :; do
		next=$(for p in $parts; do
			printf '%s\n' "$p"
			part_imports $(ls "internal/daemon/$p"/*.go | grep -v '_test\.go$')
		done | sort -u)
		[ "$next" != "$parts" ] || break
		parts=$next
	done
	printf '%s\n' $parts
}

part_imports() {
	{ grep -hoE '"github\.com/osauer/canary/v[0-9]+/internal/daemon/[a-z0-9]+"' "$@" || true; } |
		sed -E 's|.*/internal/daemon/([a-z0-9]+)"|\1|' | sort -u
}

# A broker write: a call that places, cancels, stages or previews an order.
writes='\.(Submit(Paper)?Order|Cancel(Paper)?Order|StageOrder|PlaceOrder|PreviewOrderWhatIf)[A-Za-z]*\('

case "${1:-}" in
changed)
	base=$(git merge-base HEAD main 2>/dev/null) || base=HEAD
	hits=$({ git diff --name-only "$base" --; git ls-files --others --exclude-standard; } | sort -u |
		{
			parts=" $(scope_parts | tr '\n' ' ')"
			while read -r f; do
				p=${f#internal/daemon/}
				if in_scope "$f"; then
					echo "$f"
				elif [ "$p" != "$f" ] && [ "$p" != "${p%%/*}" ] && [[ "$parts" == *" ${p%%/*} "* ]]; then
					echo "$f"
				fi
			done
		})
	[ -n "$hits" ] || exit 1
	echo "$hits"
	;;
parts)
	scope_parts
	;;
check)
	[ -n "$(scope_parts)" ] || { echo "test-sim-scope: the order path imports no part of the daemon; the import pattern is wrong" >&2; exit 1; }
	writers=$(git ls-files --cached --others --exclude-standard -- '*.go' | grep -vE '_test\.go$|/testdata/' |
		while IFS= read -r f; do [ -e "$f" ] && printf '%s\n' "$f"; done |
		xargs grep -lE "$writes" || true)
	[ -n "$writers" ] || { echo "test-sim-scope: no file sends the broker anything; the write pattern is wrong" >&2; exit 1; }
	outside=
	for f in $writers; do in_scope "$f" || outside="$outside $f"; done
	if [ -n "$outside" ]; then
		echo "test-sim-scope: these files send the broker orders but lie outside the order path make check runs the simulator tier for:" >&2
		printf '  %s\n' $outside >&2
		echo "add each to in_scope in scripts/test-sim-scope.sh" >&2
		exit 1
	fi
	;;
*)
	echo "usage: $0 changed|parts|check" >&2
	exit 2
	;;
esac
