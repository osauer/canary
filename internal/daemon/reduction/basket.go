// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reduction

import (
	"fmt"
	"math"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/optionexit"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
)

// LegBase seeds a leg's disclosure fields from a sweep candidate,
// including basis-blind position context: DollarDelta/RiskContributionCut
// describe the risk being cut, PositionUnrealizedPnL(Base) is annotation only
// and is never read by NetSweep's selection or sizing.
func LegBase(c Candidate) rpc.TradeProposalReduceLeg {
	row := c.Row
	leg := rpc.TradeProposalReduceLeg{
		ConID:                 row.ConID,
		Symbol:                strings.ToUpper(strings.TrimSpace(row.Symbol)),
		SecType:               orderbook.WireSecType(row.SecType),
		PositionQuantity:      row.Quantity,
		DollarDelta:           c.DollarDelta,
		RiskContributionCut:   c.AllocatedDollars,
		PositionUnrealizedPnL: row.UnrealizedPnL,
		Sector:                c.sector,
		Beta:                  c.beta,
	}
	if row.UnrealizedPnLBase != nil {
		v := *row.UnrealizedPnLBase
		leg.PositionUnrealizedPnLBase = &v
	}
	return leg
}

// Aggregate fills the counts, base-currency total, achieved risk
// removal, and Accepted verdict. submit=true counts placed legs as eligible;
// preview counts submit-eligible legs.
func Aggregate(res *rpc.TradeProposalReducePortfolioResult, submit bool) {
	res.LegCount = len(res.Legs)
	eligible, blocked := 0, 0
	var total, achieved float64
	fxMissing := false
	for _, leg := range res.Legs {
		ok := leg.SubmitEligible
		if submit {
			ok = leg.Placed
		}
		if ok && len(leg.Blockers) == 0 {
			eligible++
			achieved += leg.RiskContributionCut
			if leg.NotionalBase != nil {
				total += *leg.NotionalBase
			} else {
				fxMissing = true
			}
		} else {
			blocked++
		}
	}
	res.EligibleCount = eligible
	res.BlockedCount = blocked
	res.AchievedDollarDelta = achieved
	if res.TargetDollarDelta > 0 {
		pct := achieved / res.TargetDollarDelta * 100
		res.AchievedPctOfTarget = &pct
	}
	if eligible > 0 {
		if res.BaseCurrency != "" && !fxMissing {
			res.TotalNotional = total
		} else {
			res.FXIncomplete = true
			if res.BaseCurrency != "" {
				res.TotalNotional = total
			}
		}
	}
	res.Accepted = eligible > 0 && blocked == 0
	verb := "eligible"
	if submit {
		verb = "placed"
	}
	msg := fmt.Sprintf("%d %s · %d blocked of %d legs", eligible, verb, blocked, res.LegCount)
	if res.TargetDollarDelta > 0 {
		ccy := res.BaseCurrency
		if ccy == "" {
			ccy = "ccy"
		}
		pctStr := ""
		if res.AchievedPctOfTarget != nil {
			pctStr = fmt.Sprintf(" (%.0f%%)", *res.AchievedPctOfTarget)
		}
		msg += fmt.Sprintf(" · removing ~%.0f of %.0f %s targeted net delta%s", res.AchievedDollarDelta, res.TargetDollarDelta, ccy, pctStr)
	}
	res.Message = msg
}

// Review only annotates the already-sized net preview
// (net delta before and after, and every contract left unchanged with its
// reason). It uses the same position snapshot and prepared
// legs, never a second read or a new allocation. Blocked legs contribute
// nothing to the estimated reduction. Locked lines (res.Kept) join the same
// list, so the review names what is kept once.
func Review(res *rpc.TradeProposalReducePortfolioResult, pos *rpc.PositionsResult, cands []Candidate) {
	if pos == nil || res.NetDeltaIncomplete {
		return
	}
	after := res.NetDollarDeltaBefore - math.Copysign(res.AchievedDollarDelta, res.NetDollarDeltaBefore)
	res.NetDollarDeltaAfter = &after
	res.UntouchedPositions = make([]rpc.TradeProposalReduceUntouchedPosition, 0)
	prepared := make(map[rpc.ContractParams]rpc.TradeProposalReduceLeg, len(cands))
	for i, c := range cands {
		if i < len(res.Legs) {
			prepared[ReviewContract(c.Row)] = res.Legs[i]
		}
	}
	locked := map[int]bool{}
	for _, k := range res.Kept {
		if k.Reason == KeptLocked && k.ConID > 0 {
			locked[k.ConID] = true
		}
	}
	rows := append(append(make([]rpc.PositionView, 0, len(pos.Stocks)+len(pos.Options)), pos.Stocks...), pos.Options...)
	for _, row := range rows {
		if row.Quantity == 0 {
			continue
		}
		contract := ReviewContract(row)
		code, reason := "below_whole_unit", "Allocated reduction is below one whole share or contract."
		if locked[row.ConID] {
			code, reason = KeptLocked, "Locked by you; never in a bulk reduction."
		} else if leg, ok := prepared[contract]; ok {
			if leg.SubmitEligible && len(leg.Blockers) == 0 {
				continue
			}
			code, reason = "blocked", "Order preview is not eligible for submission."
			if len(leg.Blockers) > 0 {
				reason = leg.Blockers[0].Message
			}
		} else if b := optionexit.SoldAgainstBlocker(pos, row); b != nil {
			code, reason = optionexit.StrategyRequiredCode, "One leg of a multi-leg position, which trades as whole units. "+b.Action
		} else if !Eligible(row) {
			code, reason = "unsupported", "This position is outside the supported reduction scope."
		} else if dd, ok := bookdelta.DollarDelta(row, orderbook.WireSecType(row.SecType) == "OPT"); ok && dd*res.NetDollarDeltaBefore < 0 {
			code, reason = "opposite_delta", "Opposite-direction exposure stays unchanged."
		}
		res.UntouchedPositions = append(res.UntouchedPositions, rpc.TradeProposalReduceUntouchedPosition{Contract: contract, PositionQuantity: row.Quantity, Code: code, Reason: reason})
	}
}

// ReviewContract names a held contract in full, as the review lists it.
func ReviewContract(row rpc.PositionView) rpc.ContractParams {
	return rpc.ContractParams{
		ConID: row.ConID, Symbol: row.Symbol, SecType: orderbook.WireSecType(row.SecType),
		Exchange: row.Exchange, PrimaryExch: row.PrimaryExch, Currency: row.Currency,
		LocalSymbol: row.LocalSymbol, TradingClass: row.TradingClass,
		Expiry: row.Expiry, Strike: row.Strike, Right: row.Right, Multiplier: row.Multiplier,
	}
}

// PlanLeg is a leg sized without a broker preview: its notional is the
// line's own mark, and nothing about it is submit-eligible.
func PlanLeg(c Candidate) rpc.TradeProposalReduceLeg {
	leg := LegBase(c)
	if len(c.Blockers) > 0 {
		leg.Blockers = c.Blockers
		return leg
	}
	leg.Action = rpc.OrderActionSell
	if c.Row.Quantity < 0 {
		leg.Action = rpc.OrderActionBuy
	}
	leg.ReduceQuantity = c.Qty
	share := float64(c.Qty) / math.Abs(c.Row.Quantity)
	leg.Notional = math.Abs(c.Row.MarketValue) * share
	leg.NotionalCurrency = c.Row.Currency
	if c.Row.MarketValueBase != nil {
		base := math.Abs(*c.Row.MarketValueBase) * share
		leg.NotionalBase = &base
	}
	return leg
}

// TradeChanges is the signed quantity each planned leg moves its line by.
func TradeChanges(legs []rpc.TradeProposalReduceLeg) map[int]float64 {
	out := map[int]float64{}
	for _, leg := range legs {
		if leg.ConID <= 0 || leg.ReduceQuantity <= 0 || len(leg.Blockers) > 0 {
			continue
		}
		change := -float64(leg.ReduceQuantity)
		if leg.Action == rpc.OrderActionBuy {
			change = float64(leg.ReduceQuantity)
		}
		out[leg.ConID] += change
	}
	return out
}
