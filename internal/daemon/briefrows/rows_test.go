// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package briefrows

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestBriefNilMoneyAndGreeksDegradeWithoutZeroFill(t *testing.T) {
	pos := &rpc.PositionsResult{Options: []rpc.PositionView{
		{Symbol: "AAPL", SecType: "OPT", Right: "C", Quantity: 1},
		{Symbol: "SPY", SecType: "OPT", Right: "P", Quantity: 1, Multiplier: 100},
	}}
	premium := PremiumAtRisk(pos, "EUR")
	if premium.Status != rpc.BriefStatusDegraded || premium.AmountBase != nil || premium.ExcludedLegs != 2 {
		t.Fatalf("premium=%+v", premium)
	}
	hedge := HedgeCost(pos, "EUR", risk.DefaultRulebookPolicy())
	if hedge.Status != rpc.BriefStatusDegraded || hedge.AmountBase != nil || hedge.ExcludedLegs != 1 {
		t.Fatalf("hedge=%+v", hedge)
	}
}

func TestBriefRulesStatusPreservesEveryCanonicalOutcome(t *testing.T) {
	current := &rpc.RulesResult{Rules: []risk.RuleRow{
		{Status: risk.RuleStatusPass},
		{Status: risk.RuleStatusInfo},
		{Status: risk.RuleStatusWatch},
		{Status: risk.RuleStatusAct},
		{Status: risk.RuleStatusUnknown},
		{Status: risk.RuleStatusNotEvaluated},
	}}
	got := Rules(current)
	if got.Pass != 1 || got.Info != 1 || got.Watch != 1 || got.Act != 1 || got.Unknown != 1 || got.NotEvaluated != 1 || got.Status != rpc.BriefStatusAttention {
		t.Fatalf("brief rules=%+v, want one of every canonical outcome", got)
	}

	neutral := Rules(&rpc.RulesResult{Rules: []risk.RuleRow{
		{Status: risk.RuleStatusPass}, {Status: risk.RuleStatusInfo}, {Status: risk.RuleStatusNotEvaluated},
	}})
	if neutral.Status != rpc.BriefStatusOK || neutral.Unknown != 0 || neutral.Info != 1 || neutral.NotEvaluated != 1 || !strings.Contains(neutral.Detail, "1 not evaluated") {
		t.Fatalf("neutral brief rules=%+v", neutral)
	}

	future := Rules(&rpc.RulesResult{Rules: []risk.RuleRow{{Status: "future_status"}}})
	if future.Status != rpc.BriefStatusDegraded || future.Unknown != 1 {
		t.Fatalf("future brief rules=%+v, want fail-closed unknown", future)
	}
}

// The brief tells a consumer how an engaged brake clears, so a surface never
// promises an automatic release the policy does not allow.
func TestBriefLatchRowSaysHowTheBrakeClears(t *testing.T) {
	latch := rpc.BriefLatchRow{Latched: true, Release: risk.DrawdownReleaseManual}
	if row := CapitalEvents(rpc.BriefCapitalRow{}, latch); !strings.Contains(row.Detail, "human reset") {
		t.Fatalf("manual brake row = %+v", row.BriefRowState)
	}
	latch.Release = risk.DrawdownReleaseAutomatic
	if row := CapitalEvents(rpc.BriefCapitalRow{}, latch); !strings.Contains(row.Detail, "releases it automatically") {
		t.Fatalf("automatic brake row = %+v", row.BriefRowState)
	}
}

func TestBriefGammaClassificationAndQuality(t *testing.T) {
	now := time.Date(2026, 9, 4, 18, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		scope, sign string
		zero        *float64
		net         float64
		want        string
	}{
		{"spx", "", new(100.0), -10, "short_gamma"},
		{"spx", "positive", nil, 10, "long_gamma"},
		{"spy", "negative", nil, -10, "short_gamma"},
	} {
		c := &rpc.GammaZeroComputed{Scope: test.scope, AsOf: now, SpotUnderlying: 106, ZeroGamma: test.zero, GammaSign: test.sign, ProfileMetrics: &rpc.GammaProfileMetrics{GEXAtSpot: test.net}, Quality: &rpc.GammaSignalQuality{Rankability: rpc.GammaRankabilityRankable}}
		if c.ZeroGamma != nil {
			c.GapPct = new(6.0)
		}
		row := composeBriefGamma(&rpc.GammaZeroSPXResult{Status: rpc.GammaZeroStatusReady, Result: c}, true, now)
		if row.Regime != test.want || row.Insight == nil || row.Underlying != strings.ToUpper(test.scope) {
			t.Fatalf("misclassified brief: %+v", row)
		}
		if test.scope == "spy" && row.Status != rpc.BriefStatusDegraded {
			t.Fatal("SPY proxy presented as canonical")
		}
	}
}
