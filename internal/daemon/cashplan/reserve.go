// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func EffectivePriority(override *string, policy *policyfiles.CashSweep) (value, source string) {
	if override != nil {
		return *override, rpc.SettingsSourceRuntime
	}
	if policy != nil && policy.CurrencyPriority != "" {
		return policy.CurrencyPriority, rpc.SettingsSourceConfig
	}
	return rpc.CashSweepPriorityUSDFirst, "default"
}

func applyReservePolicy(p *policyfiles.CashSweep, in *Input, st *rpc.TradeProposalCashSweepStatus, now time.Time) {
	if !p.ReserveDesign() {
		return
	}
	st.CurrencyPriority = p.EffectiveCurrencyPriority()
	cushion := 10000.0
	if p.ReserveCushionEUR != nil {
		cushion = *p.ReserveCushionEUR
	}
	st.ReserveCushionEUR = new(cushion)
	if in.FundingEvidence != nil {
		st.FundingAsOf, st.FundingValidUntil = in.FundingEvidence.AsOf, in.FundingEvidence.ValidUntil
		st.ScenarioFingerprint = in.FundingEvidence.ScenarioFingerprint
	}
	rates, floors := map[string]float64{}, map[string]float64{}
	for _, ccy := range Currencies(p, *in) {
		row := in.Ledger[ccy]
		// Allocation uses EUR per native unit. The live EUR-base observer
		// must prove these rates; unsupported bases are held, not guessed.
		if in.BaseCurrency == "EUR" && in.LedgerReason == "" && row.Observed {
			rates[ccy] = row.ExchangeRate
		}
		floors[ccy], _ = p.KeepCashFor(ccy)
	}
	in.BufferAllocations, in.EffectiveReserves, st.ReserveReason = risk.CashSweepReserveAllocation(cushion, rates, floors, in.FundingEvidence, now)
	st.ReserveState = "ready"
	if st.ReserveReason != "" {
		st.ReserveState = "unavailable"
	}
}

func orderByPriority(mode string, plan *Plan) {
	if mode == "" {
		return
	}
	preferred := "USD"
	if mode == rpc.CashSweepPriorityEURFirst {
		preferred = "EUR"
	}
	slices.SortStableFunc(plan.Currencies, func(a, b CurrencyPlan) int {
		// Restoring liquidity comes before either investment preference.
		if a.Side == rpc.CashSweepSideRedeem && b.Side != rpc.CashSweepSideRedeem {
			return -1
		}
		if b.Side == rpc.CashSweepSideRedeem && a.Side != rpc.CashSweepSideRedeem {
			return 1
		}
		if mode == rpc.CashSweepPriorityBalanced {
			if d := cmp.Compare(b.Free*b.Rate, a.Free*a.Rate); d != 0 {
				return d
			}
		} else {
			if a.Status.Currency == preferred && b.Status.Currency != preferred {
				return -1
			}
			if b.Status.Currency == preferred && a.Status.Currency != preferred {
				return 1
			}
		}
		return cmp.Compare(a.Status.Currency, b.Status.Currency)
	})
	for i := range plan.Currencies {
		plan.Currencies[i].Status.PriorityRank = i + 1
	}
}

// enforceFundedReserves protects the whole additional cushion with
// actual native settled money. A not-yet-settled sale or an earmark in another
// currency cannot justify any new investment. Existing redemption gates remain.
func enforceFundedReserves(p *policyfiles.CashSweep, plan *Plan) {
	if !p.ReserveDesign() || plan.Status.ReserveState != "ready" {
		return
	}
	var gaps []string
	for _, cp := range plan.Currencies {
		c := cp.Status
		if c.EffectiveReserve == nil || c.Cash == nil || c.Committed == nil || c.SettledCashSource != rpc.CashSweepSettledSourceBroker ||
			!finite(*c.EffectiveReserve) || !finite(*c.Cash) || !finite(*c.Committed) || *c.EffectiveReserve < 0 || *c.Committed < 0 {
			gaps = append(gaps, c.Currency+" settled funding is unavailable")
		} else if *c.Cash-*c.Committed+MoneyEpsilon < *c.EffectiveReserve {
			gaps = append(gaps, c.Currency+" cash reserve is not funded")
		}
	}
	if len(gaps) == 0 {
		return
	}
	plan.Status.ReserveState = "funding_hold"
	plan.Status.ReserveReason = "reserve_native_funding_required: " + strings.Join(gaps, "; ")
	for i := range plan.Currencies {
		cp := &plan.Currencies[i]
		if cp.Side == rpc.CashSweepSideInvest {
			cp.Side = ""
			cp.Status.State, cp.Status.Reason = rpc.CashSweepStateHold, plan.Status.ReserveReason
		}
	}
}
