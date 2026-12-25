// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package briefrows

import (
	"math"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

func TestBriefPremiumAtRiskPctOfRiskCapital(t *testing.T) {
	declared, premium := 50000.0, 12500.0
	capital := rpc.BriefCapitalRow{DeclaredRiskCapitalBase: &declared}
	row := rpc.BriefMoneyCoverageRow{AmountBase: &premium}
	ready := Ready(rpc.BriefMarketSection{}, rpc.BriefCalendarSection{}, rpc.BriefRiskSection{Capital: capital},
		rpc.BriefPortfolioSection{PremiumAtRisk: row}, rpc.BriefProcessSection{}, rpc.BriefReadyProposalsRow{})
	if ready.PremiumAtRisk.PctOfRiskCapital == nil || math.Abs(*ready.PremiumAtRisk.PctOfRiskCapital-25) > 1e-9 {
		t.Fatalf("pct_of_risk_capital = %v, want 25", ready.PremiumAtRisk.PctOfRiskCapital)
	}
	// A hedge-cost row shares the type and never carries the percentage.
	if ready.HedgeCost.PctOfRiskCapital != nil {
		t.Fatalf("hedge cost row grew a risk-capital percentage: %+v", ready.HedgeCost)
	}
	// Either side missing: nil, not zero.
	for name, in := range map[string]struct {
		capital rpc.BriefCapitalRow
		premium rpc.BriefMoneyCoverageRow
	}{
		"no premium amount":  {capital: capital},
		"no declared budget": {premium: row},
	} {
		out := Ready(rpc.BriefMarketSection{}, rpc.BriefCalendarSection{}, rpc.BriefRiskSection{Capital: in.capital},
			rpc.BriefPortfolioSection{PremiumAtRisk: in.premium}, rpc.BriefProcessSection{}, rpc.BriefReadyProposalsRow{})
		if out.PremiumAtRisk.PctOfRiskCapital != nil {
			t.Fatalf("%s: pct_of_risk_capital = %v, want nil", name, *out.PremiumAtRisk.PctOfRiskCapital)
		}
	}
	// A measured zero premium over an approved budget is a genuine 0%.
	zero := 0.0
	out := Ready(rpc.BriefMarketSection{}, rpc.BriefCalendarSection{}, rpc.BriefRiskSection{Capital: capital},
		rpc.BriefPortfolioSection{PremiumAtRisk: rpc.BriefMoneyCoverageRow{AmountBase: &zero}}, rpc.BriefProcessSection{}, rpc.BriefReadyProposalsRow{})
	if out.PremiumAtRisk.PctOfRiskCapital == nil || *out.PremiumAtRisk.PctOfRiskCapital != 0 {
		t.Fatalf("zero premium pct = %v, want 0", out.PremiumAtRisk.PctOfRiskCapital)
	}
}
