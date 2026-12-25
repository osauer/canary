// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Rule 20 is a canonical alert row: it rests on account, positions and
// earnings, and an act opens an episode with its own presentation code.
func TestAlertShadowRulebookCarriesEarningsPremiumFreeze(t *testing.T) {
	if n, ok := canonicalRulebookRow(risk.RuleEarningsPremiumFreeze); !ok || n != 20 {
		t.Fatalf("canonical row = %d %v", n, ok)
	}
	if got := rulebookHealthRelevance[risk.RuleEarningsPremiumFreeze]; !slices.Equal(got, []string{"account", "positions", "earnings"}) {
		t.Fatalf("relevance = %v", got)
	}
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	result := rulebookModeTestResult(now)
	i := slices.IndexFunc(result.Rules, func(r risk.RuleRow) bool { return r.ID == risk.RuleEarningsPremiumFreeze })
	if i < 0 || len(result.Rules) != len(risk.RuleIDs()) {
		t.Fatalf("canonical rows %d, rule 20 at %d", len(result.Rules), i)
	}
	result.Rules[i].Status = risk.RuleStatusAct
	got := mapRulebook(BrokerScopeForTest("redacted", "paper"), result, now)
	if !got.Covered || len(got.Observations) != 1 || got.Observations[0].PresentationCode != rpc.AlertPresentationRulebookEarningsPremium ||
		got.Observations[0].Severity != rpc.AlertSeverityAct {
		t.Fatalf("batch = %+v", got)
	}
	// No long option open is a safe not-evaluated: nothing hides behind it.
	result.Rules[i] = risk.RuleRow{ID: risk.RuleEarningsPremiumFreeze, Number: 20, Mode: risk.RuleModeAlert,
		Status: risk.RuleStatusNotEvaluated, Reason: risk.RuleReasonNoLongOptions}
	if !rulebookSafeNotEvaluated(result.Rules[i], result) {
		t.Fatal("no long option open must count as a safe not-evaluated row")
	}
	result.Rules[i].Offenders = []risk.RuleOffender{{Symbol: "SYNTH"}}
	if rulebookSafeNotEvaluated(result.Rules[i], result) {
		t.Fatal("an offender behind a not-evaluated reason is never safe")
	}
}

// Rule 19 is a canonical alert row: an act reading opens an episode under
// rulebook_margin_headroom, and it rests on the account source alone.
func TestAlertShadowRulebookCarriesMarginHeadroom(t *testing.T) {
	if n, ok := canonicalRulebookRow(risk.RuleMarginHeadroom); !ok || n != 19 {
		t.Fatalf("canonical row = %d %v", n, ok)
	}
	if got := rulebookHealthRelevance[risk.RuleMarginHeadroom]; !slices.Equal(got, []string{"account"}) {
		t.Fatalf("relevance = %v", got)
	}
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	result := rulebookModeTestResult(now)
	i := slices.IndexFunc(result.Rules, func(r risk.RuleRow) bool { return r.ID == risk.RuleMarginHeadroom })
	if i < 0 || len(result.Rules) != len(risk.RuleIDs()) {
		t.Fatalf("canonical rows %d, rule 19 at %d", len(result.Rules), i)
	}
	result.Rules[i].Status = risk.RuleStatusAct
	got := mapRulebook(BrokerScopeForTest("redacted", "paper"), result, now)
	if !got.Covered || len(got.Observations) != 1 || got.Observations[0].PresentationCode != rpc.AlertPresentationRulebookMarginHeadroom ||
		got.Observations[0].Severity != rpc.AlertSeverityAct {
		t.Fatalf("batch = %+v", got)
	}
}

// Rule 3 without a long option is a trusted negative for the alert authority
// (no premium to budget, no offender to hide); rule 12's retired
// no_index_protection is not, because since amendment 17 a long book without
// protection is a watch. A book with no long exposure stays not evaluated.
func TestAlertComposerNotEvaluatedReasonsFollowAmendment17(t *testing.T) {
	for _, c := range []struct {
		row  risk.RuleRow
		safe bool
	}{
		{risk.RuleRow{ID: risk.RuleCashSellOnly, Status: risk.RuleStatusNotEvaluated, Reason: risk.RuleReasonNoLongOptions}, true},
		{risk.RuleRow{ID: risk.RuleCashSellOnly, Status: risk.RuleStatusNotEvaluated, Reason: risk.RuleReasonNoLongOptions, Offenders: []risk.RuleOffender{{Symbol: "AAA"}}}, false},
		{risk.RuleRow{ID: risk.RuleCashSellOnly, Status: risk.RuleStatusNotEvaluated, Reason: "available_funds_unavailable"}, false},
		{risk.RuleRow{ID: risk.RuleHedgeIntegrity, Status: risk.RuleStatusNotEvaluated, Reason: risk.RuleReasonNoLongBook}, true},
		{risk.RuleRow{ID: risk.RuleHedgeIntegrity, Status: risk.RuleStatusNotEvaluated, Reason: "no_index_protection"}, false},
	} {
		if got := rulebookSafeNotEvaluated(c.row, rpc.RulesResult{}); got != c.safe {
			t.Errorf("%s/%s (offenders %d): safe = %v, want %v", c.row.ID, c.row.Reason, len(c.row.Offenders), got, c.safe)
		}
	}

	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	result := rulebookModeTestResult(now)
	for i := range result.Rules {
		switch result.Rules[i].ID {
		case risk.RuleCashSellOnly:
			result.Rules[i].Status, result.Rules[i].Reason = risk.RuleStatusNotEvaluated, risk.RuleReasonNoLongOptions
		case risk.RuleHedgeIntegrity:
			result.Rules[i].Status, result.Rules[i].Reason = risk.RuleStatusWatch, risk.RuleReasonUnhedged
		}
	}
	got := mapRulebook(BrokerScopeForTest("redacted", "paper"), result, now)
	if !got.Covered || got.EvidenceHealth != rpc.AlertEvidenceCurrent || len(got.Observations) != 1 ||
		got.Observations[0].PresentationCode != rpc.AlertPresentationRulebookHedgeIntegrity || got.Observations[0].Severity != rpc.AlertSeverityWatch {
		t.Fatalf("batch = %+v, want a covered batch with one unhedged watch", got)
	}

	// Rules 3 and 15 read regime-banded levels now, so like rules 4 and 12
	// they rest on the regime stage: a stale stage holds their episodes.
	for _, id := range []string{risk.RuleCashSellOnly, risk.RuleNetExposure, risk.RuleExtrinsicBudget, risk.RuleHedgeIntegrity} {
		if !slices.Contains(rulebookHealthRelevance[id], "regime_stage") {
			t.Errorf("%s does not rest on the regime stage: %v", id, rulebookHealthRelevance[id])
		}
	}
	result.Status = "degraded" // the producer stamps degraded with any source not ok
	for i := range result.Rules {
		if result.Rules[i].ID == risk.RuleCashSellOnly {
			result.Rules[i].Status, result.Rules[i].Reason = risk.RuleStatusPass, ""
		}
	}
	for i := range result.InputHealth {
		if result.InputHealth[i].Source == "regime_stage" {
			result.InputHealth[i].Status = rpc.SourceStatusStale
		}
	}
	stale := mapRulebook(BrokerScopeForTest("redacted", "paper"), result, now)
	if !slices.Contains(stale.UncoveredRules, risk.RuleCashSellOnly) || !slices.Contains(stale.UncoveredRules, risk.RuleNetExposure) {
		t.Fatalf("a stale regime stage left rules 3 and 15 covered: %+v", stale.UncoveredRules)
	}
}
