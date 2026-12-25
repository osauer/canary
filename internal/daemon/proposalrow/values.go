// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposalrow

import (
	"math"
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
)

func nonEmptyString(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func cloneFloat64Ptr(in *float64) *float64 {
	if in == nil {
		return nil
	}
	return new(*in)
}

func positiveFinite(v float64) bool { return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) }

// AddBlocker adds a blocker unless its code stands already.
func AddBlocker(blockers []rpc.TradingBlocker, next rpc.TradingBlocker) []rpc.TradingBlocker {
	for _, blocker := range blockers {
		if blocker.Code == next.Code {
			return blockers
		}
	}
	return append(blockers, next)
}
