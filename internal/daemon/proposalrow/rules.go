// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposalrow

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// ThetaSuppression records a near-expiry option that cleared the DTE and dust
// floors but was deliberately NOT turned into a close proposal — almost always
// because it is intrinsic-dominated. It is journaled (not served) so the
// extrinsic floor can be calibrated against real holdings.
type ThetaSuppression struct {
	Key     string
	Reason  string
	Message string
}

// ThetaRow evaluates one held option for theta hygiene. It returns at most
// one of: a proposal (ok=true; possibly State=Blocked with a remediation
// blocker) or a suppression record to journal. Theta only erodes EXTRINSIC
// (time) value, so the materiality test is the extrinsic share of the premium —
// not absolute dollar theta, which merely scales with position size and price.
func ThetaRow(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, row rpc.PositionView, sources rpc.TradeProposalSourceFingerprints, now time.Time) (rpc.TradeProposal, bool, *ThetaSuppression) {
	if !strings.EqualFold(row.SecType, "OPTION") && !strings.EqualFold(row.SecType, "OPT") || row.Quantity == 0 || row.Theta == nil {
		return rpc.TradeProposal{}, false, nil
	}
	dte, ok := OptionDTE(row.Expiry, now)
	if !ok || dte > policy.Buckets.ThetaHygiene.MaxDTE {
		return rpc.TradeProposal{}, false, nil
	}
	mult := float64(max(row.Multiplier, 1))
	qtyAbs := math.Abs(row.Quantity)
	thetaPerDay := math.Abs(*row.Theta * row.Quantity * mult)
	// Dust floor: cheaply skip trivially small positions before the extrinsic
	// math. This is NOT the materiality gate (see protectionThetaPolicy).
	if thetaPerDay < policy.Buckets.ThetaHygiene.MinAbsThetaPerDay {
		return rpc.TradeProposal{}, false, nil
	}

	qty := int(math.Ceil(qtyAbs))
	action := rpc.OrderActionSell
	if row.Quantity < 0 {
		action = rpc.OrderActionBuy
	}

	// Extrinsic decomposition from fields already on the row. If the
	// underlying spot or a usable mark is missing or the row is stale, we
	// cannot separate intrinsic from time value and therefore cannot assert
	// the close is non-destructive. Surface a blocked row with remediation
	// rather than silently dropping what was previously a visible proposal.
	mark := row.Mark
	if mark <= 0 {
		mark = row.ValuationMark
	}
	if row.Underlying == nil || mark <= 0 || row.Stale {
		p := New(policy, status, sources, now, rpc.TradeProposalBucketThetaHygiene, row, action, qty, rpc.OrderPositionEffectClose, fmt.Sprintf("option expires in %d DTE; time-value at risk is unknown without a fresh quote", dte))
		p.ThetaPerDay = thetaPerDay
		p.Score = thetaPerDay
		p.Details = []string{fmt.Sprintf("dte=%d", dte)}
		p.State = rpc.TradeProposalStateBlocked
		p.Blockers = []rpc.TradingBlocker{{Code: "extrinsic_uncomputable", Message: "underlying spot or option mark is unavailable or stale; refresh during 09:30-16:00 ET so the Greeks and underlying tick are present before assessing theta hygiene"}}
		return p, true, nil
	}

	intrinsicPerShare := risk.OptionIntrinsicPerShare(row.Right, *row.Underlying, row.Strike)
	extrinsicPerShare := mark - intrinsicPerShare
	extrinsicPctOfMark := extrinsicPerShare / mark * 100
	if extrinsicPerShare <= 0 || extrinsicPctOfMark < policy.Buckets.ThetaHygiene.MinExtrinsicPctOfMark {
		// Intrinsic-dominated (or a stale mark sitting below intrinsic).
		// Closing forfeits intrinsic value and delta exposure to "save" a
		// decay that is mostly not at risk; theta hygiene does not apply. This
		// is also the correct outcome for a SHORT option whose extrinsic has
		// already decayed away — there is no time value left to harvest by
		// buying it back. Suppress and journal for floor calibration.
		key := Key(rpc.TradeProposalBucketThetaHygiene, orderbook.HeldContract(row, orderbook.WireSecType(row.SecType)), action)
		msg := fmt.Sprintf("%s suppressed reason=intrinsic_dominated extrinsic_pct=%.1f dte=%d theta_per_day=%.0f qty=%.0f", strings.ToUpper(strings.TrimSpace(row.Symbol)), extrinsicPctOfMark, dte, thetaPerDay, row.Quantity)
		return rpc.TradeProposal{}, false, &ThetaSuppression{Key: key, Reason: "intrinsic_dominated", Message: msg}
	}

	// Genuine time-value bleed. Rank by the forfeitable extrinsic dollars over
	// the remaining life — bounded by projected decay so a thin-theta leg
	// cannot out-rank a fast-decaying near-expiry one. Absolute dollar theta is
	// kept only as the rendered headline (counts/CLI/SPA), never as the rank.
	extrinsicTotal := extrinsicPerShare * qtyAbs * mult
	extrinsicAtRisk := math.Min(extrinsicTotal, thetaPerDay*float64(max(dte, 1)))
	thetaPctOfExtrinsic := math.Abs(*row.Theta) / extrinsicPerShare * 100

	p := New(policy, status, sources, now, rpc.TradeProposalBucketThetaHygiene, row, action, qty, rpc.OrderPositionEffectClose, fmt.Sprintf("%.0f%% of premium is time value decaying into %d DTE; ~$%.0f extrinsic at risk (intrinsic value and delta are unaffected)", extrinsicPctOfMark, dte, extrinsicAtRisk))
	p.ThetaPerDay = thetaPerDay
	p.Score = extrinsicAtRisk
	p.Details = []string{
		fmt.Sprintf("dte=%d", dte),
		fmt.Sprintf("extrinsic_pct=%.0f", extrinsicPctOfMark),
		fmt.Sprintf("extrinsic_at_risk=%.0f", extrinsicAtRisk),
		fmt.Sprintf("theta_pct_extrinsic=%.0f", thetaPctOfExtrinsic),
	}
	// Transaction-cost guard. row.SpreadPct is never populated for option legs
	// (only the stock-quote enrichment path sets it), so compute the spread
	// from the option's own bid/ask: a close that crosses a spread wider than
	// policy can cost more than the extrinsic it would save.
	if spreadPct, ok := optionSpreadPct(row); ok && spreadPct > policy.Buckets.ThetaHygiene.MaxSpreadPctOfMid {
		p.State = rpc.TradeProposalStateBlocked
		p.Blockers = []rpc.TradingBlocker{{Code: "wide_spread", Message: fmt.Sprintf("option spread %.1f%% exceeds policy max %.1f%% of mid; the round-trip exit cost likely exceeds the extrinsic this would save", spreadPct, policy.Buckets.ThetaHygiene.MaxSpreadPctOfMid)}}
	}
	return p, true, nil
}

// optionSpreadPct is the bid/ask spread as a percentage of mid, computed from
// the option leg's own quote. Returns ok=false when the quote is missing or
// crossed/locked.
func optionSpreadPct(row rpc.PositionView) (float64, bool) {
	if row.OptionBid == nil || row.OptionAsk == nil {
		return 0, false
	}
	bid, ask := *row.OptionBid, *row.OptionAsk
	mid := (bid + ask) / 2
	if mid <= 0 || ask < bid {
		return 0, false
	}
	return (ask - bid) / mid * 100, true
}

// RiskReductionRow turns one issuer trim plan into a reduce-only order
// on the leg the plan reduces, capped by max_order_notional; the remainder
// waits for the next cycle.
func RiskReductionRow(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, plan risk.IssuerTrimPlan, row rpc.PositionView, nlv float64, baseCcy string, sources rpc.TradeProposalSourceFingerprints, now time.Time) (rpc.TradeProposal, bool) {
	if row.Symbol == "" || row.Quantity == 0 || !SupportedSecType(row.SecType) || !positiveFinite(nlv) {
		return rpc.TradeProposal{}, false
	}
	action := rpc.OrderActionSell
	if row.Quantity < 0 {
		action = rpc.OrderActionBuy
	}
	maxQty := int(math.Ceil(math.Abs(row.Quantity)))
	qty := int(math.Ceil(plan.Quantity - 1e-9))
	capped := false
	mark := math.Abs(row.Mark)
	if mark <= 0 {
		mark = math.Abs(row.ValuationMark)
	}
	if mark > 0 {
		mult := float64(max(row.Multiplier, 1))
		if byNotional := int(math.Max(1, math.Floor(policy.Buckets.RiskReduction.MaxOrderNotional/(mark*mult)))); qty > byNotional {
			qty, capped = byNotional, true
		}
	}
	qty = max(1, min(qty, maxQty))
	effect := rpc.OrderPositionEffectReduce
	if qty == maxQty {
		effect = rpc.OrderPositionEffectClose
	}
	// Percentages are kept to 1e-6 so float noise in the scenario sums never
	// reads as a different level (29.999999… is 30).
	lossPct := math.Round(plan.LossBeforeBase/nlv*100*1e6) / 1e6
	// The loss after is priced for the quantity this order proposes, which
	// max_order_notional may cap below the plan's.
	afterBase := plan.LossAfter(float64(qty))
	afterPct := math.Round(afterBase/nlv*100*1e6) / 1e6
	var reason string
	switch {
	case !plan.Reachable:
		reason = fmt.Sprintf("%s can lose %.1f%% of NLV at worst, at or above the %s%% cap; trimming this leg alone lowers it to %.1f%%, still above the %s%% watch level",
			plan.Issuer, lossPct, RulebookLimitText(plan.ActPct), afterPct, RulebookLimitText(plan.WatchPct))
	case afterBase > plan.TargetBase+1e-6:
		reason = fmt.Sprintf("%s can lose %.1f%% of NLV at worst, at or above the %s%% cap; this order lowers it to %.1f%%, and the rest of the trim to the %s%% watch level waits for the next cycle",
			plan.Issuer, lossPct, RulebookLimitText(plan.ActPct), afterPct, RulebookLimitText(plan.WatchPct))
	default:
		reason = fmt.Sprintf("%s can lose %.1f%% of NLV at worst, at or above the %s%% cap; this trim returns it to the %s%% watch level",
			plan.Issuer, lossPct, RulebookLimitText(plan.ActPct), RulebookLimitText(plan.WatchPct))
	}
	p := New(policy, status, sources, now, rpc.TradeProposalBucketRiskReduction, row, action, qty, effect, reason)
	p.Details = append(p.Details, "worst-case loss nets every leg on the issuer from current marks (Rulebook rule 1)")
	if !plan.Reachable {
		p.Details = append(p.Details, "other legs keep the issuer above its watch level; rolls and collars are not ranked yet")
	}
	if capped {
		p.Details = append(p.Details, "capped at max_order_notional; the rest waits for the next cycle")
	}
	p.Issuer = plan.Issuer
	p.IssuerLossPctNLV = new(lossPct)
	p.IssuerLossAfterPctNLV = new(afterPct)
	p.IssuerTargetPctNLV = new(plan.WatchPct)
	excess := math.Max(plan.LossBeforeBase-plan.TargetBase, 0)
	p.RiskExcessNotional = excess
	p.RiskExcessCurrency = baseCcy
	p.RiskExcessNotionalBase = new(excess)
	p.Score = lossPct
	return p, true
}

// RulebookLimitText renders a policy limit exactly as configured, the way
// the Rulebook's evidence does (7.5 stays 7.5, 40 stays 40).
func RulebookLimitText(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// OptionDTE is the number of days to an expiry.
func OptionDTE(expiry string, now time.Time) (int, bool) {
	expiry = strings.TrimSpace(expiry)
	var t time.Time
	var err error
	switch len(expiry) {
	case len("20060102"):
		t, err = time.ParseInLocation("20060102", expiry, now.Location())
	case len("2006-01-02"):
		t, err = time.ParseInLocation("2006-01-02", expiry, now.Location())
	default:
		return 0, false
	}
	if err != nil {
		return 0, false
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	expiryDay := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return int(expiryDay.Sub(today) / (24 * time.Hour)), true
}
