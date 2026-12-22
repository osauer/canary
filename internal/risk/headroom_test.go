// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package risk

import "testing"

func TestEvaluateRulebookComputesFailClosedPreCliffHeadroom(t *testing.T) {
	nlv := 100000.0
	excess := 40000.0
	fx := 1.0
	pol := DefaultRulebookPolicy()
	eval := EvaluateRulebook(RuleInputs{
		Account:             SourceState{Healthy: true},
		Positions:           SourceState{Healthy: true},
		NLVBase:             &nlv,
		ExcessLiquidityBase: &excess,
		Earnings:            map[string]EarningsInput{"SYNTH": {NotApplicable: true}},
		Names: []NameInput{
			{
				Symbol:               "SYNTH",
				HasStockLeg:          true,
				StockQuantity:        80,
				StockMark:            100,
				StockFXToBase:        &fx,
				MarketValueBase:      8000,
				ExposureBase:         8000,
				ExposureBaseComplete: true,
			},
		},
	}, pol)

	var r1, r19 *RuleRow
	for i := range eval.Rows {
		switch eval.Rows[i].ID {
		case RuleSingleNameExposure:
			r1 = &eval.Rows[i]
		case RuleMarginHeadroom:
			r19 = &eval.Rows[i]
		}
	}
	if r1 == nil || r1.RemainingRoom == nil || r1.ConsumedPct == nil || *r1.RemainingRoom <= 0 || *r1.ConsumedPct <= 0 {
		t.Fatalf("single-name rule missing positive pre-cliff headroom: %+v", r1)
	}
	if r19 == nil || r19.RemainingRoom == nil || *r19.RemainingRoom <= 0 || r19.ConsumedPct != nil {
		t.Fatalf("margin headroom floor rule expected positive RemainingRoom and nil ConsumedPct: %+v", r19)
	}

	// Lower-bound partial readings never claim remaining room (fail-closed).
	rem, pct := ruleHeadroom(RuleRow{
		ID:                   RuleNetExposure,
		Mode:                 RuleModeAlert,
		Status:               RuleStatusWatch,
		Observed:             new(65.0),
		Threshold:            new(60.0),
		ActThreshold:         new(80.0),
		ObservedIsLowerBound: true,
	})
	if rem != nil || pct != nil {
		t.Fatalf("lower-bound partial reading fabricated headroom: rem=%v pct=%v", rem, pct)
	}
}
