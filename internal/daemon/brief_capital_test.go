// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/briefrows"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// approvedTestConstitution is a synthetic, fully decided version-1 policy:
// every material key carries a value, so UnapprovedKeys is empty. The numbers
// are fixture arithmetic only, never a recommendation.
func approvedTestConstitution() *risk.Constitution {
	return &risk.Constitution{
		Kind: risk.ConstitutionKind, SchemaVersion: 1, PolicyID: "risk-constitution", PolicyVersion: 1,
		Capital: risk.ConstitutionCapital{
			BaseCurrency: "EUR", ProtectedFloor: new(80000.0), DeclaredRiskCapital: new(50000.0),
			MaxEquityAgeMinutes: new(240), MaxUnreconciledDays: new(45),
		},
		Drawdown: risk.ConstitutionDrawdown{WarnConsumedPct: new(10.0), BlockConsumedPct: new(20.0), BlockEnforcement: risk.EnforcementHard},
		Override: risk.ConstitutionOverride{MaxDurationHours: new(72)},
		Recon: risk.ConstitutionRecon{
			AmountTolerancePct: new(1.0), AmountToleranceMin: new(25.0), DateWindowBusinessDays: new(3), MaxReportAgeDays: new(7),
		},
	}
}

func TestBriefCapitalRowCarriesConstitutionFiguresOnlyWhenApproved(t *testing.T) {
	now := time.Date(2026, time.September, 21, 9, 0, 0, 0, time.UTC)
	effective := 42000.0
	report := rpc.CapitalStateReport{Tier: risk.CapitalTierOK, Enforcement: risk.EnforcementHard, EffectiveRiskCapitalBase: &effective, BaseCurrency: "EUR"}

	// Approved: every figure is served and the effective base comes from the verdict.
	approved := briefrows.Risk(&rpc.RiskPolicyResult{Status: rpc.RiskPolicyStatusActive, Capital: report}, approvedTestConstitution(), now)
	row := approved.Capital
	if row.WarnPct == nil || row.BlockPct == nil || row.ProtectedFloorBase == nil || row.DeclaredRiskCapitalBase == nil || row.EffectiveRiskCapitalBase == nil {
		t.Fatalf("approved constitution left figures nil: %+v", row)
	}
	if *row.WarnPct != 10 || *row.BlockPct != 20 || *row.ProtectedFloorBase != 80000 || *row.DeclaredRiskCapitalBase != 50000 || *row.EffectiveRiskCapitalBase != 42000 {
		t.Fatalf("figures = warn %v block %v floor %v declared %v effective %v", *row.WarnPct, *row.BlockPct, *row.ProtectedFloorBase, *row.DeclaredRiskCapitalBase, *row.EffectiveRiskCapitalBase)
	}
	// The JSON names are the wire contract Desk reads.
	raw, _ := json.Marshal(row)
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"warn_pct", "block_pct", "protected_floor_base", "declared_risk_capital_base", "effective_risk_capital_base"} {
		if _, ok := wire[key]; !ok {
			t.Fatalf("capital row JSON lacks %s: %s", key, raw)
		}
	}

	// Unapproved: one missing material key hides every figure, including the
	// ones the file does carry, and the tier reads unapproved.
	partial := approvedTestConstitution()
	partial.Capital.DeclaredRiskCapital = nil
	unapprovedReport := report
	unapprovedReport.Tier, unapprovedReport.EffectiveRiskCapitalBase = risk.CapitalTierUnapproved, nil
	unapproved := briefrows.Risk(&rpc.RiskPolicyResult{Status: rpc.RiskPolicyStatusActive, Capital: unapprovedReport, Unapproved: partial.UnapprovedKeys()}, partial, now)
	row = unapproved.Capital
	if row.WarnPct != nil || row.BlockPct != nil || row.ProtectedFloorBase != nil || row.DeclaredRiskCapitalBase != nil || row.EffectiveRiskCapitalBase != nil {
		t.Fatalf("unapproved constitution served figures: %+v", row)
	}
	raw, _ = json.Marshal(row)
	wire = map[string]any{}
	_ = json.Unmarshal(raw, &wire)
	for _, key := range []string{"warn_pct", "block_pct", "protected_floor_base", "declared_risk_capital_base", "effective_risk_capital_base"} {
		if _, ok := wire[key]; ok {
			t.Fatalf("unapproved capital row JSON still carries %s: %s", key, raw)
		}
	}

	// Absent: no constitution at all leaves the row unavailable and bare.
	absent := briefrows.Risk(&rpc.RiskPolicyResult{Status: rpc.RiskPolicyStatusAbsent}, nil, now)
	if absent.Capital.DeclaredRiskCapitalBase != nil || absent.Capital.Status != rpc.BriefStatusUnavailable {
		t.Fatalf("absent constitution row = %+v", absent.Capital)
	}

	// Pre-cliff headroom: when ConsumedPct is measured on an approved constitution,
	// remaining_to_warn_pct, remaining_to_block_pct and remaining_to_block_base are reported.
	consumed := 8.5
	measured := report
	measured.ConsumedPct = &consumed
	withHeadroom := briefrows.Risk(&rpc.RiskPolicyResult{Status: rpc.RiskPolicyStatusActive, Capital: measured}, approvedTestConstitution(), now)
	capRow := withHeadroom.Capital
	if capRow.RemainingToWarnPct == nil || *capRow.RemainingToWarnPct != 1.5 ||
		capRow.RemainingToBlockPct == nil || *capRow.RemainingToBlockPct != 11.5 ||
		capRow.RemainingToBlockBase == nil || *capRow.RemainingToBlockBase != 5750 {
		t.Fatalf("unexpected pre-cliff capital headroom: warn=%v block=%v base=%v", capRow.RemainingToWarnPct, capRow.RemainingToBlockPct, capRow.RemainingToBlockBase)
	}
}
