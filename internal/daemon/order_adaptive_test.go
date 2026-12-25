// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

func TestAdaptiveModifyCannotLoseKnownAlgorithm(t *testing.T) {
	view := rpc.OrderView{Symbol: "SYN", SecType: "STK", Action: "BUY", OrderType: "LMT", TIF: "DAY", Quantity: 2, Remaining: 2, LimitPrice: 20, AlgoKnown: true, AlgoStrategy: "Adaptive"}
	draft := rpc.OrderDraft{Contract: rpc.ContractParams{Symbol: "SYN", SecType: "STK"}, Action: "BUY", OrderType: "LMT", TIF: "DAY", Quantity: 1, LimitPrice: 20}
	if err := validateModifyDraft(view, draft); err == nil {
		t.Fatal("incomplete Adaptive observation became plain limit")
	}
}
