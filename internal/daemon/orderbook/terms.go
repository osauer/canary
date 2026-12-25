// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"math"
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func trailSpecFromLifecycle(ev ibkrlib.OrderLifecycleEvent) *rpc.OrderTrailSpec {
	switch strings.ToUpper(strings.TrimSpace(ev.OrderType)) {
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
	default:
		return nil
	}
	trail := &rpc.OrderTrailSpec{
		Basis:            rpc.OrderTrailBasisInstrumentPrice,
		InitialStopPrice: ev.TrailStopPrice,
	}
	if ev.TrailingPercent > 0 {
		trail.OffsetType = rpc.OrderTrailOffsetPercent
		trail.TrailingPercent = new(ev.TrailingPercent)
	} else if ev.AuxPrice > 0 {
		trail.OffsetType = rpc.OrderTrailOffsetAmount
		trail.TrailingAmount = new(ev.AuxPrice)
	}
	if ev.LmtPriceOffset > 0 {
		trail.LimitOffset = new(ev.LmtPriceOffset)
	}
	if trail.InitialStopPrice <= 0 && trail.TrailingPercent == nil && trail.TrailingAmount == nil && trail.LimitOffset == nil {
		return nil
	}
	return trail
}

func TrailSpecsEquivalent(a, b *rpc.OrderTrailSpec) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	eq := func(x, y *float64) bool {
		if x == nil || y == nil {
			return x == nil && y == nil
		}
		return math.Abs(*x-*y) <= 1e-9
	}
	return eq(a.TrailingAmount, b.TrailingAmount) &&
		eq(a.TrailingPercent, b.TrailingPercent) &&
		eq(a.LimitOffset, b.LimitOffset) &&
		math.Abs(a.InitialStopPrice-b.InitialStopPrice) <= 1e-9
}

// Legacy callbacks cannot certify Adaptive. Preserve pre-existing plain-order
// handling when algorithm metadata is unavailable, but never ignore a known
// broker strategy or convert an incomplete Adaptive observation to plain.
func OrderAlgorithmMatches(expectedPriority, observedPriority, observedStrategy string, known bool) bool {
	if expectedPriority != observedPriority {
		return false
	}
	if expectedPriority != "" {
		return known && observedStrategy == "Adaptive"
	}
	return observedStrategy == ""
}

func CloneTrailSpec(in *rpc.OrderTrailSpec) *rpc.OrderTrailSpec {
	if in == nil {
		return nil
	}
	out := *in
	for _, v := range []**float64{&out.TrailingPercent, &out.TrailingAmount, &out.LimitOffset} {
		if *v != nil {
			*v = new(**v)
		}
	}
	return &out
}
