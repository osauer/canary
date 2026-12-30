// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mcp

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// roll_from_expiry and roll_from_strike turn an option buy into one roll: the
// daemon is asked about both contracts at the net price, and the answer states
// them, the total and the brake exemption. A partial or contradictory roll is
// refused before any daemon call, and a daemon without rolls stages nothing.
func TestStagingOrderRolls(t *testing.T) {
	var calls []string
	var asked rpc.OrderPreviewParams
	known, brake := true, true
	daemon := rpc.CallerFunc(func(_ context.Context, method string, params, out any) error {
		calls = append(calls, method)
		var answer any = rpc.OrderStageResult{Staged: true, Where: "waits in TWS"}
		if method == rpc.MethodOrderPreview {
			raw, _ := json.Marshal(params)
			asked = rpc.OrderPreviewParams{}
			if err := json.Unmarshal(raw, &asked); err != nil {
				t.Fatal(err)
			}
			review := rpc.OrderPreviewResult{PreviewToken: "tok", PreviewTokenScope: rpc.OrderTokenScopeStage, SubmitEligible: true, Position: rpc.OrderPositionImpact{Effect: rpc.OrderPositionEffectRoll},
				Draft: rpc.OrderDraft{Action: "BUY", Quantity: asked.Quantity, LimitPrice: *asked.LimitPrice, Contract: rpc.ContractParams{Symbol: "SYNTHB", SecType: "BAG", Currency: "USD", Multiplier: 100}}}
			if known {
				leg := func(c rpc.ContractParams, before, after float64) rpc.StrategyOrderLeg {
					c.Multiplier = 100
					return rpc.StrategyOrderLeg{Contract: c, Quantity: asked.Quantity, Before: before, After: after}
				}
				review.Draft.Roll = &rpc.OptionRoll{Sell: leg(asked.Roll.Sell, 4, 2), Buy: leg(asked.Roll.Buy, 0, 2)}
			}
			if brake {
				review.Warnings = []rpc.DataWarning{{Code: rpc.RollPassesBrakeCode}}
			}
			answer = review
		}
		raw, _ := json.Marshal(answer)
		return json.Unmarshal(raw, out)
	})
	in := stageOrderArgs{Action: "buy", Symbol: "synthb", Quantity: 2, LimitPrice: 1.45, RollFromExpiry: "2030-01-18", RollFromStrike: 100, Expiry: "2030-06-21", Strike: 105, Right: "call"}
	raw, err := stageOrder(t.Context(), daemon, in)
	var out stageOrderResult
	if err != nil || json.Unmarshal(raw, &out) != nil || !out.Staged || !slices.Equal(calls, []string{rpc.MethodOrderPreview, rpc.MethodOrderStage}) {
		t.Fatalf("roll: %v, calls %v, %s", err, calls, raw)
	}
	held := rpc.ContractParams{Symbol: "SYNTHB", SecType: "OPT", Expiry: "20300118", Strike: 100, Right: "C"}
	later := held
	later.Expiry, later.Strike = "20300621", 105
	if !asked.Stage || asked.Contract.SecType != "BAG" || asked.Roll == nil || asked.Roll.Sell != held || asked.Roll.Buy != later || *asked.LimitPrice != 1.45 {
		t.Fatalf("review asked for = %+v", asked)
	}
	r := out.Review.Roll
	if r == nil || r.Sells.Expiry != "2030-01-18" || r.Sells.Strike != 100 || r.Sells.PositionNow != 4 || r.Sells.PositionThen != 2 || r.Buys.Expiry != "2030-06-21" || r.Buys.Quantity != 2 ||
		r.NetPrice != 1.45 || r.TotalNetPrice != 290 || !r.BrakeExemptionUsed || !strings.Contains(out.Review.PositionEffect, "opens the later one") {
		t.Fatalf("the answer does not state the roll: %s", raw)
	}
	brake, in.ReviewOnly = false, true
	raw, err = stageOrder(t.Context(), daemon, in)
	if err != nil || !strings.Contains(string(raw), `"drawdown_brake_exemption_used":false`) {
		t.Fatalf("a roll the brake never met: %v, %s", err, raw)
	}

	known, in.ReviewOnly, calls = false, false, nil
	if _, err := stageOrder(t.Context(), daemon, in); err == nil || !strings.Contains(err.Error(), "Nothing was staged") || !slices.Equal(calls, []string{rpc.MethodOrderPreview}) {
		t.Fatalf("a daemon without rolls: err %v, calls %v", err, calls)
	}
	for name, edit := range map[string]func(*stageOrderArgs){
		"strike alone":    func(a *stageOrderArgs) { a.RollFromExpiry = "" },
		"expiry alone":    func(a *stageOrderArgs) { a.RollFromStrike = 0 },
		"not a date":      func(a *stageOrderArgs) { a.RollFromExpiry = "January" },
		"no later option": func(a *stageOrderArgs) { a.Expiry, a.Strike, a.Right = "", 0, "" },
		"a sale":          func(a *stageOrderArgs) { a.Action = "sell" },
		"with a buy-back": func(a *stageOrderArgs) { a.Replaces = "canary-sale" },
		"at no net price": func(a *stageOrderArgs) { a.LimitPrice = 0 },
		"at a net credit": func(a *stageOrderArgs) { a.LimitPrice = -1 },
		"negative strike": func(a *stageOrderArgs) { a.RollFromStrike = -100 },
	} {
		calls = nil
		bad := in
		edit(&bad)
		if _, err := stageOrder(t.Context(), daemon, bad); err == nil || len(calls) != 0 {
			t.Errorf("%s: err %v, calls %v; want a refusal before any daemon call", name, err, calls)
		}
	}
}
