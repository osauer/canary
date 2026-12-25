// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package briefrows

import (
	"fmt"
	"math"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// CapitalEvents frames the current latch and adjusted-peak provenance as
// the Review movement's capital-events row. It regroups existing facts only —
// no new journal read — and inherits the latch/capital condition so an engaged
// latch or an absent constitution never reads as a clean "no events" line.
func CapitalEvents(capital rpc.BriefCapitalRow, latch rpc.BriefLatchRow) rpc.BriefCapitalEventsRow {
	row := rpc.BriefCapitalEventsRow{
		BriefRowState:      briefview.OKState("no capital events this session; adjusted-peak provenance shown"),
		Latched:            latch.Latched,
		LatchedAt:          latch.At,
		LatchProvisional:   latch.Provisional,
		LatchAgeDays:       latch.AgeDays,
		ConsumedPctAtLatch: latch.ConsumedPctAtLatch,
		AdjustedPeakBase:   capital.AdjustedPeakBase,
		PeakAsOf:           capital.PeakAsOf,
		BaseCurrency:       capital.BaseCurrency,
		ReportCoverageTo:   latch.ReportCoverageTo,
		ReportCheckedAt:    latch.ReportCheckedAt,
	}
	switch {
	case capital.Status == rpc.BriefStatusUnavailable:
		row.BriefRowState = briefview.UnavailableState("risk constitution absent; capital events cannot be evaluated")
	case latch.Latched && latch.Provisional:
		row.BriefRowState = briefview.AttentionState("drawdown latch engaged provisionally; awaiting the broker statement that covers the latch day")
	case latch.Latched && latch.Release == risk.DrawdownReleaseAutomatic:
		row.BriefRowState = briefview.AttentionState("drawdown brake engaged this episode; verified recovery below the block threshold releases it automatically")
	case latch.Latched:
		row.BriefRowState = briefview.AttentionState("drawdown latch engaged this episode and remains open until a human reset")
	}
	return row
}

// Risk frames the constitution's capital state. constitution is
// the active policy the report was evaluated against; its declared figures
// reach the capital row only while the capital section is approved, so a row
// with a nil declared_risk_capital_base means the owner has not decided it.
func Risk(policy *rpc.RiskPolicyResult, constitution *risk.Constitution, now time.Time) rpc.BriefRiskSection {
	out := rpc.BriefRiskSection{}
	if policy == nil || policy.Status == rpc.RiskPolicyStatusAbsent {
		state := briefview.UnavailableState("risk constitution absent; capital controls are unapproved")
		out.Capital.BriefRowState, out.Latch.BriefRowState, out.Overrides.BriefRowState, out.PolicyDrift.BriefRowState = state, state, state, state
		out.BriefRowState = state
		return out
	}
	c := policy.Capital
	out.Capital = rpc.BriefCapitalRow{BriefRowState: briefview.OKState("constitution capital state"), Tier: c.Tier,
		Enforcement: c.Enforcement, ConsumedPct: c.ConsumedPct, DrawdownBase: c.DrawdownBase,
		AdjustedPeakBase: c.AdjustedPeakBase, PeakAsOf: c.PeakAsOf, BaseCurrency: c.BaseCurrency}
	briefCapitalRowFigures(&out.Capital, policy, constitution)
	// The capital status derives from the values it shows: a breached tier or
	// a fully consumed budget can never render ok, whatever produced it. The
	// shadow and advisory enforcement classes are retired, so
	// the block copy always states the refusal.
	blockDetail := "drawdown block tier is breached; risk-adding orders are refused until it clears, and reductions, closes, cancels and hedges stay open"
	switch {
	case c.Tier == risk.CapitalTierBlock || c.BlockLatched || (c.ConsumedPct != nil && *c.ConsumedPct >= 100):
		out.Capital.BriefRowState = briefview.AttentionState(blockDetail)
	case c.Tier == risk.CapitalTierWarn:
		out.Capital.BriefRowState = briefview.AttentionState("advisory drawdown tier is breached; consumed risk capital needs eyes")
	case len(policy.Unapproved) > 0 || c.Tier == risk.CapitalTierUnapproved || c.ConsumedPct == nil:
		out.Capital.BriefRowState = briefview.DegradedState("one or more capital inputs or policy decisions are unapproved")
	case c.Tier == risk.CapitalTierUnknown:
		out.Capital.BriefRowState = briefview.DegradedState("capital state cannot be evaluated from current inputs")
	}
	out.Latch = rpc.BriefLatchRow{BriefRowState: briefview.OKState("drawdown latch is not engaged"), Latched: c.BlockLatched, At: c.LatchedAt,
		Provisional: c.LatchProvisional, ConsumedPctAtLatch: c.LatchConsumedPct}
	if constitution != nil {
		out.Latch.Release = constitution.EffectiveDrawdownRelease()
	}
	if c.BlockLatched {
		age := max(int(now.Sub(c.LatchedAt).Hours()/24), 0)
		out.Latch.AgeDays = &age
		// An engaged latch is an active risk state, not a healthy steady
		// state; it holds attention until the journaled human reset or, under
		// automatic release, verified recovery below the block threshold.
		if c.LatchProvisional {
			out.Latch.BriefRowState = briefview.AttentionState("drawdown latch is engaged provisionally; the broker statement covering the latch day will confirm it or dissolve it")
		} else if constitution.ReleasesAutomatically() {
			out.Latch.BriefRowState = briefview.AttentionState("drawdown brake is engaged; verified recovery below the block threshold releases it automatically without resetting the peak")
		} else {
			out.Latch.BriefRowState = briefview.AttentionState("drawdown latch is engaged and remains so until a human reset")
		}
	}
	out.Overrides.BriefRowState = briefview.OKState("no active overrides")
	for _, o := range policy.Overrides {
		if o.Active && !now.After(o.ExpiresAt) {
			out.Overrides.Rows = append(out.Overrides.Rows, rpc.BriefOverride{Control: o.Control, ExpiresAt: o.ExpiresAt})
		}
	}
	if len(out.Overrides.Rows) > 0 {
		verb := "widen"
		if len(out.Overrides.Rows) == 1 {
			verb = "widens"
		}
		out.Overrides.BriefRowState = briefview.AttentionState(fmt.Sprintf("%d active %s temporarily %s policy controls",
			len(out.Overrides.Rows), wording.PluralNoun(len(out.Overrides.Rows), "override"), verb))
	}
	out.PolicyDrift.SignoffRequired = policy.SignoffRequired
	out.PolicyDrift.PolicyID, out.PolicyDrift.PolicyVersion = policy.PolicyID, policy.PolicyVersion
	out.PolicyDrift.BriefRowState = briefview.OKState("all approval pins match")
	unavailable := 0
	for _, pin := range policy.Inventory {
		if pin.Status != "match" {
			out.PolicyDrift.Rows = append(out.PolicyDrift.Rows, pin)
		}
		if pin.Status == "unavailable" {
			unavailable++
		}
	}
	switch {
	case unavailable > 0:
		out.PolicyDrift.BriefRowState = briefview.DegradedState(fmt.Sprintf("%d sibling-policy pin(s) cannot read a live identity", unavailable))
	case len(out.PolicyDrift.Rows) == 0:
	case policy.SignoffRequired:
		out.PolicyDrift.BriefRowState = briefview.DegradedState(fmt.Sprintf("%d sibling-policy approval pin(s) do not match", len(out.PolicyDrift.Rows)))
	default:
		out.PolicyDrift.BriefRowState = briefview.OKState(fmt.Sprintf("%d sibling-policy pin(s) differ from live; sign-off is not required", len(out.PolicyDrift.Rows)))
	}
	out.BriefRowState = SectionState("risk and limits", out.Capital.BriefRowState, out.Latch.BriefRowState,
		out.Overrides.BriefRowState, out.PolicyDrift.BriefRowState)
	return out
}

// briefCapitalRowFigures copies the constitution's ladder and capital numbers
// onto the row. Every figure stays nil while the constitution is absent or any
// material key is unapproved: a partially written policy renders as undecided,
// not as the subset of numbers that happen to exist.
func briefCapitalRowFigures(row *rpc.BriefCapitalRow, policy *rpc.RiskPolicyResult, constitution *risk.Constitution) {
	if row == nil || policy == nil || constitution == nil {
		return
	}
	if policy.Capital.Tier == risk.CapitalTierUnapproved || len(policy.Unapproved) > 0 || len(constitution.UnapprovedKeys()) > 0 {
		return
	}
	own := func(v *float64) *float64 {
		if v == nil {
			return nil
		}
		return new(*v)
	}
	row.WarnPct = own(constitution.Drawdown.WarnConsumedPct)
	row.BlockPct = own(constitution.Drawdown.BlockConsumedPct)
	row.ProtectedFloorBase = own(constitution.Capital.ProtectedFloor)
	row.DeclaredRiskCapitalBase = own(constitution.Capital.DeclaredRiskCapital)
	row.EffectiveRiskCapitalBase = own(policy.Capital.EffectiveRiskCapitalBase)
	if row.ConsumedPct != nil && !math.IsNaN(*row.ConsumedPct) && !math.IsInf(*row.ConsumedPct, 0) {
		if row.WarnPct != nil {
			remWarn := math.Round((*row.WarnPct-*row.ConsumedPct)*100) / 100
			row.RemainingToWarnPct = &remWarn
		}
		if row.BlockPct != nil {
			remBlock := math.Round((*row.BlockPct-*row.ConsumedPct)*100) / 100
			row.RemainingToBlockPct = &remBlock
			if row.DeclaredRiskCapitalBase != nil {
				remBase := math.Round((*row.DeclaredRiskCapitalBase*(*row.BlockPct-*row.ConsumedPct)/100)*100) / 100
				row.RemainingToBlockBase = &remBase
			}
		}
	}
}
