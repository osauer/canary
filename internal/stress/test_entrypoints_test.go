// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stress

import "github.com/osauer/canary/v4/internal/rpc"

// Short forms of production entry points that only tests call. They live
// here so the shipped package holds nothing production cannot reach.

// ComposeMethods lists Compose's sequential reads, including the optional P&L
// retry; MethodStressSnapshot's daemon deadline must cover all of them.
func ComposeMethods() []string {
	return []string{rpc.MethodAccountSummary, rpc.MethodPositionsList, rpc.MethodRegimeSnapshot, rpc.MethodMarketEventsSnapshot, rpc.MethodRulesSnapshot, rpc.MethodAccountSummary}
}
