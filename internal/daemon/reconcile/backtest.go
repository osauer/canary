// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reconcile

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	backtestEODNote     = "statement series is EOD; the runtime observes intraday — small peak and crossing divergence is expected"
	backtestGenesisNote = "replay starts at runtime genesis; earlier statement history informs the flow review only"
)

// ReplayPrerequisites names what the capital replay is missing.
func ReplayPrerequisites(ctx riskcapital.CapitalReplayContext, pol *risk.Constitution) []string {
	var missing []string
	if !ctx.Seeded {
		missing = append(missing, "seeded runtime capital state")
	}
	// Keep the policy checks explicit: these values are operator-owned and
	// the replay must never invent a threshold.
	if pol == nil || pol.Drawdown.WarnConsumedPct == nil {
		missing = append(missing, "drawdown.warn_consumed_pct")
	}
	if pol == nil || pol.Drawdown.BlockConsumedPct == nil {
		missing = append(missing, "drawdown.block_consumed_pct")
	}
	if pol == nil || pol.Capital.DeclaredRiskCapital == nil {
		missing = append(missing, "capital.declared_risk_capital")
	}
	return missing
}

// ReplayCapital walks the statements' daily equity through the drawdown ladder
// and compares its peak and crossings with what the runtime recorded.
func ReplayCapital(merged Merged, ctx riskcapital.CapitalReplayContext, warnPct, blockPct, declared float64, warnRuntimeAt time.Time) *rpc.ReconBacktestReplay {
	replay := &rpc.ReconBacktestReplay{
		Notes: []string{backtestEODNote, backtestGenesisNote},
	}
	comparable := map[string]*rpc.ReconEquityCheck{}
	for key, row := range merged.EquityByDay {
		day := row.ReportDate.UTC().Format("2006-01-02")
		if sample, ok := ctx.DailyValuation[day]; ok {
			comparable[day] = CompareValuation(row, merged.StatementByDay[key], sample)
		}
	}
	var days []flexstmt.EquityRow
	for _, row := range merged.EquityByDay {
		if ctx.GenesisAt.IsZero() || !riskcapital.UTCDateBefore(row.ReportDate, ctx.GenesisAt) {
			days = append(days, row)
		}
	}
	sort.Slice(days, func(i, j int) bool { return days[i].ReportDate.Before(days[j].ReportDate) })
	replay.Days = len(days)
	if len(days) > 0 {
		replay.FirstDay = days[0].ReportDate
		replay.LastDay = days[len(days)-1].ReportDate
	}

	var eraFlows []riskcapital.ReconFlow
	for _, flow := range merged.Flows {
		if ctx.GenesisAt.IsZero() || !riskcapital.UTCDateBefore(flow.ValueDate, ctx.GenesisAt) {
			eraFlows = append(eraFlows, flow)
		}
	}
	sort.Slice(eraFlows, func(i, j int) bool {
		if eraFlows[i].ValueDate.Equal(eraFlows[j].ValueDate) {
			return eraFlows[i].ID < eraFlows[j].ID
		}
		return eraFlows[i].ValueDate.Before(eraFlows[j].ValueDate)
	})

	flowIndex := 0
	var cumulative float64
	var havePeak, sawWarn, sawBlock bool
	for _, row := range days {
		day := row.ReportDate.UTC().Format("2006-01-02")
		for flowIndex < len(eraFlows) && eraFlows[flowIndex].ValueDate.UTC().Format("2006-01-02") <= day {
			cumulative += eraFlows[flowIndex].AmountBase
			flowIndex++
		}
		adjusted := row.TotalBase - cumulative
		if !havePeak || adjusted > replay.ReplayedPeakBase {
			havePeak = true
			replay.ReplayedPeakBase = adjusted
			replay.ReplayedPeakAt = row.ReportDate
		}
		consumed := (replay.ReplayedPeakBase - adjusted) / declared * 100
		if !sawWarn && consumed >= warnPct {
			replay.Crossings = append(replay.Crossings, rpc.ReconBacktestCrossing{
				Tier: "warn", ReplayedAt: row.ReportDate, ReplayedConsumedPct: consumed, RuntimeAt: warnRuntimeAt,
			})
			sawWarn = true
		}
		if !sawBlock && consumed >= blockPct {
			replay.Crossings = append(replay.Crossings, rpc.ReconBacktestCrossing{
				Tier: "block", ReplayedAt: row.ReportDate, ReplayedConsumedPct: consumed, RuntimeAt: ctx.LatchedAt,
			})
			sawBlock = true
		}
		if sample, ok := ctx.DailyEquity[day]; ok && row.TotalBase != 0 {
			div := (sample - row.TotalBase) / math.Abs(row.TotalBase) * 100
			replay.RawSameDayComparisons++
			if replay.MaxRawSameDayDivergencePct == nil || math.Abs(div) > math.Abs(*replay.MaxRawSameDayDivergencePct) {
				replay.MaxRawSameDayDivergencePct = &div
			}
		}
		if check := comparable[day]; check != nil && check.DivergencePct != nil {
			div := *check.DivergencePct
			replay.SameDayComparisons++
			if replay.MaxSameDayDivergencePct == nil || math.Abs(div) > math.Abs(*replay.MaxSameDayDivergencePct) {
				replay.MaxSameDayDivergencePct = &div
			}
		}
	}

	runtimePeak := ctx.AdjustedPeakBase
	replay.RuntimePeakBase = &runtimePeak
	replay.RuntimePeakAt = ctx.PeakAsOf
	if ctx.AdjustedPeakBase != 0 {
		div := (replay.ReplayedPeakBase - ctx.AdjustedPeakBase) / ctx.AdjustedPeakBase * 100
		replay.PeakDivergencePct = &div
	}
	return replay
}

// BacktestReportID pins the backtest's inputs and what it found.
func BacktestReportID(res *rpc.ReconBacktestResult, fingerprintKey, scopeIdentity string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|%s|", scopeIdentity, res.CoverageFrom.UTC().Format(time.RFC3339), res.CoverageTo.UTC().Format(time.RFC3339),
		res.StatementAsOf.UTC().Format(time.RFC3339), fingerprintKey)
	for _, flow := range res.Flows {
		fmt.Fprintf(h, "%s|%s|%t\n", flow.LineID, flow.Status, flow.Dismissed)
	}
	if res.Replay != nil {
		for _, crossing := range res.Replay.Crossings {
			fmt.Fprintf(h, "%s|%s\n", crossing.Tier, crossing.ReplayedAt.UTC().Format(time.RFC3339))
		}
	}
	return "backtest-" + hex.EncodeToString(h.Sum(nil))[:16]
}
