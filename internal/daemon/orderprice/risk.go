// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderprice

import (
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

const gapScenarioPct = 5.0

// PositionStopReference is StopReference, with an option measured from its own
// quote where it has one.
func PositionStopReference(row rpc.PositionView, action string) (float64, string, time.Time) {
	if strings.EqualFold(row.SecType, "OPTION") || strings.EqualFold(row.SecType, "OPT") {
		reference, _, ok := optionTrailReference(row, action)
		if ok {
			if strings.EqualFold(action, rpc.OrderActionBuy) {
				return reference, "ask", row.PriceAt
			}
			return reference, "bid", row.PriceAt
		}
	}
	return StopReference(row, action)
}

// StopRisk is what a proposal's stop loses if it fills where it rests, and if
// the market gaps past it.
func StopRisk(prop rpc.TradeProposal, row rpc.PositionView, acct *rpc.AccountResult, reference float64) *rpc.TradeProposalStopRisk {
	if reference <= 0 || prop.Trail == nil || prop.Trail.InitialStopPrice <= 0 {
		return &rpc.TradeProposalStopRisk{WarningCodes: []string{"stop_risk_reference_unavailable"}}
	}
	stop := prop.Trail.InitialStopPrice
	distance := stopDistance(prop.Action, reference, stop)
	if distance < 0 {
		return &rpc.TradeProposalStopRisk{ReferencePrice: cloneFloat64Ptr(&reference), StopPrice: cloneFloat64Ptr(&stop), WarningCodes: []string{"stop_on_wrong_side_of_reference"}}
	}
	distancePct := distance / reference * 100
	multiplier := max(row.Multiplier, 1)
	loss := distance * float64(max(prop.Quantity, 0)) * float64(multiplier)
	currency := riskCurrency(row, prop)
	base, baseCurrency, pctNLV := baseRiskFields(loss, currency, row, acct)
	gapPrice := gapExecutionPrice(prop.Action, stop, gapScenarioPct)
	gapDistance := stopDistance(prop.Action, reference, gapPrice)
	gapLoss := gapDistance * float64(max(prop.Quantity, 0)) * float64(multiplier)
	gapBase, _, gapPctNLV := baseRiskFields(gapLoss, currency, row, acct)
	return &rpc.TradeProposalStopRisk{
		ReferencePrice:      cloneFloat64Ptr(&reference),
		StopPrice:           cloneFloat64Ptr(&stop),
		Distance:            cloneFloat64Ptr(&distance),
		DistancePct:         cloneFloat64Ptr(&distancePct),
		Quantity:            prop.Quantity,
		Multiplier:          multiplier,
		EstimatedLoss:       cloneFloat64Ptr(&loss),
		Currency:            currency,
		EstimatedLossBase:   base,
		BaseCurrency:        baseCurrency,
		EstimatedLossPctNLV: pctNLV,
		GapScenario: &rpc.TradeProposalStopRiskGap{
			Label:                 "5pct_beyond_stop",
			GapPct:                gapScenarioPct,
			AssumedExecutionPrice: cloneFloat64Ptr(&gapPrice),
			EstimatedLoss:         cloneFloat64Ptr(&gapLoss),
			EstimatedLossBase:     gapBase,
			EstimatedLossPctNLV:   gapPctNLV,
		},
	}
}

// StopLadder is what stops at other distances would lose beside the one a
// proposal carries.
func StopLadder(prop rpc.TradeProposal, row rpc.PositionView, acct *rpc.AccountResult, reference float64) []rpc.TradeProposalStopLadderStep {
	if reference <= 0 || prop.Trail == nil {
		return nil
	}
	seen := map[string]bool{}
	steps := []rpc.TradeProposalStopLadderStep{}
	add := func(label, kind string, pct float64) {
		if pct <= 0 || math.IsNaN(pct) || math.IsInf(pct, 0) {
			return
		}
		key := kind + ":" + strings.TrimRight(strings.TrimRight(formatFloatKey(pct), "0"), ".")
		if seen[key] {
			return
		}
		seen[key] = true
		stop := stopPriceForPct(prop.Action, reference, pct, prop.Contract)
		loss := stopDistance(prop.Action, reference, stop) * float64(max(prop.Quantity, 0)) * float64(max(row.Multiplier, 1))
		base, _, pctNLV := baseRiskFields(loss, riskCurrency(row, prop), row, acct)
		steps = append(steps, rpc.TradeProposalStopLadderStep{
			Label:               label,
			Kind:                kind,
			Percent:             cloneFloat64Ptr(&pct),
			StopPrice:           cloneFloat64Ptr(&stop),
			EstimatedLoss:       cloneFloat64Ptr(&loss),
			EstimatedLossBase:   base,
			EstimatedLossPctNLV: pctNLV,
			ReferencePrice:      cloneFloat64Ptr(&reference),
		})
	}
	add("5%", "fixed_5pct", 5)
	add("10%", "fixed_10pct", 10)
	if prop.TrailSizing != nil {
		add("policy chosen", "policy_chosen", prop.TrailSizing.ChosenPct)
		if prop.TrailSizing.ATRCandidatePct != nil {
			add("ATR candidate", "atr_candidate", *prop.TrailSizing.ATRCandidatePct)
		}
		add("policy min", "policy_min", prop.TrailSizing.PolicyMinPct)
		add("policy max", "policy_max", prop.TrailSizing.PolicyMaxPct)
	}
	return steps
}

func stopDistance(action string, reference, stop float64) float64 {
	if strings.EqualFold(action, rpc.OrderActionBuy) {
		return stop - reference
	}
	return reference - stop
}

func stopPriceForPct(action string, reference, pct float64, contract rpc.ContractParams) float64 {
	amount := CeilToTick(reference*pct/100, StopTick(contract, reference))
	return TrailStart(action, reference, amount, contract)
}

func gapExecutionPrice(action string, stop, pct float64) float64 {
	if strings.EqualFold(action, rpc.OrderActionBuy) {
		return stop * (1 + pct/100)
	}
	return stop * (1 - pct/100)
}

func baseRiskFields(loss float64, currency string, row rpc.PositionView, acct *rpc.AccountResult) (*float64, string, *float64) {
	var base *float64
	baseCurrency := ""
	if acct != nil {
		baseCurrency = strings.ToUpper(strings.TrimSpace(acct.BaseCurrency))
	}
	fx := 0.0
	if row.FXRate != nil && *row.FXRate > 0 {
		fx = *row.FXRate
	} else if baseCurrency != "" && strings.EqualFold(baseCurrency, currency) {
		fx = 1
	}
	if fx > 0 {
		v := loss * fx
		base = &v
	}
	var pct *float64
	if acct != nil && acct.NetLiquidation > 0 && base != nil {
		v := *base / acct.NetLiquidation * 100
		pct = &v
	}
	return base, baseCurrency, pct
}

func riskCurrency(row rpc.PositionView, prop rpc.TradeProposal) string {
	if c := strings.ToUpper(strings.TrimSpace(row.Currency)); c != "" {
		return c
	}
	return strings.ToUpper(strings.TrimSpace(prop.Contract.Currency))
}

func formatFloatKey(v float64) string {
	return strings.TrimSpace(strings.TrimRight(strings.TrimRight(strconv.FormatFloat(v, 'f', 6, 64), "0"), "."))
}
