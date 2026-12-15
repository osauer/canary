// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package risk

import "testing"

func TestOptionLinePremiumUnknownWhenUnmeasured(t *testing.T) {
	in := RuleInputs{
		BaseCurrency: "USD",
		NLVBase:      new(100000.0),
		Names: []NameInput{{
			Symbol: "AAPL",
			Legs: []LegInput{{
				Desc:            "AAPL 20270115 C 200",
				Right:           "C",
				Quantity:        1,
				MarketValueBase: 0,
				CostBasisBase:   nil,
			}},
		}},
	}
	pol := DefaultRulebookPolicy()
	pol.Modes[RuleOptionLinePremium] = RuleModeAlert
	ev := EvaluateRulebook(in, pol)
	found := rowByID(t, ev, RuleOptionLinePremium)
	if found.Status != RuleStatusUnknown {
		t.Fatalf("Rule 2 status = %s, want %s when long option has nil cost and zero mark", found.Status, RuleStatusUnknown)
	}
}
