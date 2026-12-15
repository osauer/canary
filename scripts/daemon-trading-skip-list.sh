#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

# Emit top-level Test* names in internal/daemon that are provably independent
# of the -tags trading build mode, for sharded-go-test.sh -skip-file on the
# trading daemon leg. Every skipped test runs under -race in test-daemon-default.
#
# Conservative rule: any *_test.go file that carries a trading build constraint
# OR mentions any trading-tagged symbol, write/order/proposal/reduce/bundle RPC,
# TradingStatus/CanWrite, dispatchRaw, Server.Start, or order-preview server
# helper is KEPT in test-daemon-trading. Only pure unit-test files that touch
# none of those surfaces are emitted here.
set -euo pipefail

dir=${1:-internal/daemon}
pattern='go:build[[:space:]]+.*trading|tradingBuild|tradingEnabled|TradingStatus|CanWrite|brokerWrite|OrderPlace|OrderModify|OrderCancel|OrderExercise|ProposalSubmit|OpportunitySubmit|MandateCutStep|ProtectiveOCA|ProtectiveStopGuard|StockEntryStop|MethodOrder|MethodTradeProposals|MethodReduce|MethodBundle|MethodOpportunities|handleOrderPlace|handleOrderModify|handleOrderCancel|handleExercise|placeOrder|modifyOrder|cancelOrder|proposalPlaceOrder|proposalCancelOrder|proposalSubmit|submitOptionExercise|stepMandateCut|protectiveStopGuard|protectiveOCA|withdrawUnprotected|pre_authorised|preAuthorised|dispatchRaw|\.Start\(|newOrderPreviewTestServer|trading_disabled|order_place_trading|mandate_cut_step|protective_oca|protective_stop_guard|stock_entry_stop|proposal_submit|opportunity_submit'

for f in "$dir"/*_test.go; do
	[ -f "$f" ] || continue
	# Skip any file with a //go:build directive (conservative: tagged files stay in matrix).
	if grep -qE '^//go:build ' "$f"; then
		continue
	fi
	if grep -qiE "$pattern" "$f"; then
		continue
	fi
	sed -nE 's/^func (Test[A-Za-z0-9_]+)\(.*/\1/p' "$f"
done | grep -vx 'TestMain' | sort -u
