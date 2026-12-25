// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
)

// SourceProposals is the source an order carries when it was sent for a
// proposal.
const SourceProposals = "trade_proposals"

// IsStop reports whether an order rests at a stop, fixed or trailing.
func IsStop(order rpc.OrderView) bool {
	switch strings.ToUpper(strings.TrimSpace(order.OrderType)) {
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT, "STP", "STP LMT", "STOP", "STOP LIMIT":
		return true
	default:
		return false
	}
}

// NeedsReconciling reports whether an order's state or its link to the entry or
// the position is no longer known.
func NeedsReconciling(order rpc.OrderView) bool {
	if order.EntryLink != nil && order.EntryState == "relationship_unknown" {
		return true
	}
	return strings.EqualFold(order.ReconciliationState, "position_mismatch") ||
		order.LifecycleStatus == rpc.OrderLifecycleUnknownReconcileRequired
}

// SourceReduction tags the order journal so a discretionary percentage trim
// is distinguishable from a daemon-generated protection proposal in audit.
const SourceReduction = "manual_reduce"
