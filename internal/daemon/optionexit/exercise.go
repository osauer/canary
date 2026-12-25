// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionexit

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// CoverageByUnderlying finds the protection row of each underlying by symbol.
func CoverageByUnderlying(summary *rpc.ProtectionCoverageSummary) map[string]rpc.ProtectionCoverageRow {
	out := map[string]rpc.ProtectionCoverageRow{}
	if summary == nil {
		return out
	}
	for _, row := range summary.ByUnderlying {
		symbol := strings.ToUpper(strings.TrimSpace(row.Underlying))
		if symbol == "" {
			continue
		}
		out[symbol] = row
	}
	return out
}

// ExerciseOpportunity compares exercising a held long option with selling it at
// the bid, and returns the row when exercise is worth more by the policy's
// margins. The row is blocked unless the exercise closes or reduces the stock
// position and its quotes are current. It says nothing about funding, which
// the daemon checks against the account.
func ExerciseOpportunity(policy policyfiles.Opportunity, status rpc.OpportunityPolicyStatus, row, stock rpc.PositionView, sources rpc.OpportunitySourceFingerprints, now time.Time, coverageRows ...rpc.ProtectionCoverageRow) (rpc.Opportunity, bool) {
	if !strings.EqualFold(orderbook.WireSecType(row.SecType), "OPT") || row.Quantity <= 0 {
		return rpc.Opportunity{}, false
	}
	var coverage rpc.ProtectionCoverageRow
	if len(coverageRows) > 0 {
		coverage = coverageRows[0]
	}
	qty := int(math.Floor(row.Quantity))
	if qty <= 0 {
		return rpc.Opportunity{}, false
	}
	right := strings.ToUpper(strings.TrimSpace(row.Right))
	if right != "C" && right != "P" {
		return rpc.Opportunity{}, false
	}
	policyBucket := policy.Buckets.OptionExercise
	contract := orderbook.HeldContract(row, "OPT")
	underlying := exerciseUnderlying(row, stock)
	multiplier := max(row.Multiplier, 1)
	shareChange := float64(qty * multiplier)
	if right == "P" {
		shareChange = -shareChange
	}
	before := stock.Quantity
	after := before + shareChange
	effect := exercisePositionEffect(before, after)

	opp := rpc.Opportunity{
		Key:                      exerciseKey(rpc.OpportunityBucketOptionExercise, contract, rpc.OpportunityActionExercise),
		State:                    rpc.OpportunityStateGenerated,
		Bucket:                   rpc.OpportunityBucketOptionExercise,
		Symbol:                   contract.Symbol,
		SecType:                  "OPT",
		Action:                   rpc.OpportunityActionExercise,
		ExerciseAction:           rpc.ExerciseActionExercise,
		Quantity:                 qty,
		MaxQuantity:              qty,
		PositionQuantity:         row.Quantity,
		PositionEffect:           effect,
		UnderlyingQuantityBefore: before,
		UnderlyingQuantityAfter:  after,
		UnderlyingShareChange:    shareChange,
		Contract:                 contract,
		UnderlyingContract:       underlying,
		ExpectedGainCurrency:     nonEmptyString(row.Currency, stock.Currency),
		OptionBid:                row.OptionBid,
		UnderlyingBid:            stock.Bid,
		UnderlyingAsk:            stock.Ask,
		Reason:                   "option exercise candidate",
		PolicyID:                 policy.PolicyID,
		PolicyVersion:            policy.PolicyVersion,
		PolicyFingerprint:        status.Fingerprint,
		SourceFingerprints:       sources,
		CreatedAt:                now,
	}
	opp.PostExerciseRisk = postExerciseRisk(opp, coverage)
	switch effect {
	case rpc.ExercisePositionEffectClose, rpc.ExercisePositionEffectReduce:
	default:
		addBlocker := func(code, message, action string) {
			opp.Blockers = proposalrow.AddBlocker(opp.Blockers, rpc.TradingBlocker{Code: code, Message: message, Action: action})
		}
		addBlocker("exercise_not_reduce_only", "option exercise would "+effect+" the underlying exposure; Canary only submits exercises that close or reduce an existing position", "Use an ordinary reviewed order if you deliberately want to open, increase, or flip exposure.")
	}
	if opp.ExpectedGainCurrency == "" {
		opp.ExpectedGainCurrency = "USD"
	}
	addBlocker := func(code, message, action string) {
		opp.Blockers = proposalrow.AddBlocker(opp.Blockers, rpc.TradingBlocker{Code: code, Message: message, Action: action})
	}
	if policyBucket.RequireRTH && !marketcal.USOptionsOpen(now) {
		addBlocker("options_rth_required", "option exercise opportunities require regular U.S. options trading hours in this policy", "Refresh opportunities during regular U.S. options trading hours (09:30-16:15 ET on trading days).")
	}
	if policyBucket.RequireAmericanStyle && !americanEquityOption(row, stock) {
		addBlocker("exercise_style_unknown_or_unsupported", "option exercise style is not confirmed as a U.S. equity or ETF style contract", "Use TWS Option Exercise manually for non-U.S., index, cash-settled, or unknown-style options.")
	}
	maxQuoteAge, _ := policyBucket.MaxQuoteAgeDuration()
	if row.Stale || row.PriceAt.IsZero() || now.Sub(row.PriceAt) > maxQuoteAge {
		addBlocker("option_quote_stale", "option quote context is stale or unavailable", "Refresh opportunities after live option bid/ask data updates.")
	}
	if !stock.PriceAt.IsZero() && now.Sub(stock.PriceAt) > maxQuoteAge {
		addBlocker("underlying_quote_stale", "underlying quote context is stale", "Refresh opportunities after live underlying bid/ask data updates.")
	}

	underlyingPrice, underlyingOK := exercisePrice(right, row, stock)
	if !underlyingOK {
		return rpc.Opportunity{}, false
	}
	intrinsicPerShare := 0.0
	switch right {
	case "C":
		intrinsicPerShare = max(underlyingPrice-row.Strike, 0)
	case "P":
		intrinsicPerShare = max(row.Strike-underlyingPrice, 0)
	}
	if intrinsicPerShare <= 0 {
		return rpc.Opportunity{}, false
	}
	if row.OptionBid == nil || *row.OptionBid < 0 {
		return rpc.Opportunity{}, false
	}
	closePerShare := max(*row.OptionBid, 0)
	opp.IntrinsicValue = intrinsicPerShare * float64(qty) * float64(multiplier)
	opp.CloseValue = closePerShare * float64(qty) * float64(multiplier)
	opp.ExpectedGain = opp.IntrinsicValue - opp.CloseValue
	opp.Score = opp.ExpectedGain
	gainPct := opp.ExpectedGain / opp.IntrinsicValue * 100
	if opp.ExpectedGain < policyBucket.MinTotalGain || gainPct < policyBucket.MinGainPctIntrinsic {
		return rpc.Opportunity{}, false
	}
	opp.Details = append(opp.Details,
		fmt.Sprintf("intrinsic %.2f %s", opp.IntrinsicValue, opp.ExpectedGainCurrency),
		fmt.Sprintf("sell-at-bid value %.2f %s", opp.CloseValue, opp.ExpectedGainCurrency),
		fmt.Sprintf("expected gain %.2f %s", opp.ExpectedGain, opp.ExpectedGainCurrency),
	)
	if len(opp.Blockers) == 0 {
		opp.Reason = "exercise value exceeds executable option close value"
	} else {
		opp.Reason = "blocked exercise value exceeds executable option close value"
	}
	if len(opp.Blockers) > 0 {
		opp.State = rpc.OpportunityStateBlocked
	}
	return opp, true
}

func exerciseUnderlying(row, stock rpc.PositionView) rpc.ContractParams {
	symbol := strings.ToUpper(strings.TrimSpace(row.Symbol))
	if stock.Symbol != "" {
		return orderbook.HeldContract(stock, orderbook.WireSecType(stock.SecType))
	}
	return rpc.ContractParams{Symbol: symbol, SecType: "STK", Exchange: "SMART", Currency: nonEmptyString(row.Currency, "USD"), Multiplier: 1}
}

func exercisePrice(right string, row, stock rpc.PositionView) (float64, bool) {
	switch right {
	case "C":
		if stock.Bid != nil && *stock.Bid > 0 {
			return *stock.Bid, true
		}
	case "P":
		if stock.Ask != nil && *stock.Ask > 0 {
			return *stock.Ask, true
		}
	}
	if row.Underlying != nil && *row.Underlying > 0 {
		return *row.Underlying, false
	}
	return 0, false
}

func americanEquityOption(row, stock rpc.PositionView) bool {
	if !strings.EqualFold(nonEmptyString(row.Currency, stock.Currency), "USD") {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(stock.SecType)) {
	case "STOCK", "STK", "ETF":
		return true
	default:
		return false
	}
}

func exercisePositionEffect(before, after float64) string {
	const eps = 1e-9
	if math.Abs(before) <= eps {
		if math.Abs(after) <= eps {
			return rpc.ExercisePositionEffectUnknown
		}
		return rpc.ExercisePositionEffectOpen
	}
	if math.Abs(after) <= eps {
		return rpc.ExercisePositionEffectClose
	}
	if before > 0 && after > 0 || before < 0 && after < 0 {
		if math.Abs(after) < math.Abs(before) {
			return rpc.ExercisePositionEffectReduce
		}
		if math.Abs(after) > math.Abs(before) {
			return rpc.ExercisePositionEffectIncrease
		}
		return rpc.ExercisePositionEffectUnknown
	}
	return rpc.ExercisePositionEffectFlip
}

func postExerciseRisk(opp rpc.Opportunity, coverage rpc.ProtectionCoverageRow) *rpc.OpportunityPostExerciseRisk {
	riskChange := exerciseRiskChange(opp.PositionEffect)
	ctx := &rpc.OpportunityPostExerciseRisk{
		Underlying:     strings.ToUpper(strings.TrimSpace(nonEmptyString(opp.UnderlyingContract.Symbol, opp.Symbol))),
		BeforeQuantity: opp.UnderlyingQuantityBefore,
		AfterQuantity:  opp.UnderlyingQuantityAfter,
		ShareChange:    opp.UnderlyingShareChange,
		PositionEffect: opp.PositionEffect,
		RiskChange:     riskChange,
		RiskOpened:     riskChange == rpc.ExerciseRiskChangeOpened,
		RiskIncreased:  riskChange == rpc.ExerciseRiskChangeIncreased,
		RiskFlipped:    riskChange == rpc.ExerciseRiskChangeFlipped,
	}
	if coverage.State != "" {
		ctx.ProtectionCoverageState = coverage.State
		ctx.CurrentProtectedQuantity = coverage.ProtectedQuantity
		ctx.CurrentUnprotectedQuantity = coverage.UnprotectedQuantity
		ctx.CurrentUnprotectedNotionalBase = coverage.UnprotectedNotionalBase
		ctx.UnprotectedNotionalBaseCurrency = coverage.UnprotectedNotionalBaseCurrency
	} else if math.Abs(opp.UnderlyingQuantityAfter) > 1e-9 {
		ctx.ProtectionCoverageState = rpc.ProtectionCoverageStateUnknown
	}
	review, reason, warnings := exerciseProtectionReview(opp, coverage)
	ctx.ProtectionReviewNeeded = review
	ctx.ProtectionReviewReason = reason
	ctx.WarningCodes = append(ctx.WarningCodes, warnings...)
	return ctx
}

func exerciseRiskChange(effect string) string {
	switch strings.ToLower(strings.TrimSpace(effect)) {
	case rpc.ExercisePositionEffectClose:
		return rpc.ExerciseRiskChangeClosed
	case rpc.ExercisePositionEffectReduce:
		return rpc.ExerciseRiskChangeReduced
	case rpc.ExercisePositionEffectOpen:
		return rpc.ExerciseRiskChangeOpened
	case rpc.ExercisePositionEffectIncrease:
		return rpc.ExerciseRiskChangeIncreased
	case rpc.ExercisePositionEffectFlip:
		return rpc.ExerciseRiskChangeFlipped
	default:
		return rpc.ExerciseRiskChangeUnknown
	}
}

func exerciseProtectionReview(opp rpc.Opportunity, coverage rpc.ProtectionCoverageRow) (bool, string, []string) {
	state := strings.ToLower(strings.TrimSpace(coverage.State))
	currentHasProtectiveOrder := coverage.ProtectedQuantity > 1e-9 || len(coverage.Orders) > 0
	switch state {
	case rpc.ProtectionCoverageStateOrphanedOrder, rpc.ProtectionCoverageStateReconcileRequired:
		return true, "current protective order already needs reconciliation before relying on post-exercise coverage", []string{"stale_protective_order"}
	}
	if math.Abs(opp.UnderlyingQuantityAfter) <= 1e-9 {
		if currentHasProtectiveOrder {
			return true, "exercise would flatten the underlying; reconcile or cancel remaining protective stops after exercise", []string{"exercise_flattens_protected_underlying"}
		}
		return false, "", nil
	}
	switch exerciseRiskChange(opp.PositionEffect) {
	case rpc.ExerciseRiskChangeOpened, rpc.ExerciseRiskChangeIncreased, rpc.ExerciseRiskChangeFlipped:
		return true, "exercise opens, increases, or flips underlying exposure; review protective stops after exercise", []string{"exercise_increases_underlying_risk"}
	case rpc.ExerciseRiskChangeReduced:
		return true, "exercise reduces but leaves underlying exposure; reconcile protective stop quantity after exercise", []string{"exercise_changes_remaining_exposure"}
	case rpc.ExerciseRiskChangeUnknown:
		return true, "post-exercise exposure effect is unknown; review protection before relying on the new position", []string{"exercise_effect_unknown"}
	}
	switch state {
	case "", rpc.ProtectionCoverageStateUnknown:
		return true, "post-exercise protection coverage cannot be confirmed from the current snapshot", []string{"protection_coverage_unavailable"}
	case rpc.ProtectionCoverageStateCovered:
		return false, "", nil
	default:
		return true, "remaining underlying exposure is not fully covered by current protective stops", []string{"remaining_exposure_not_fully_covered"}
	}
}

func exerciseKey(bucket string, contract rpc.ContractParams, action string) string {
	raw := strings.Join([]string{bucket, strings.ToUpper(contract.Symbol), strings.ToUpper(contract.SecType), strings.ToUpper(contract.LocalSymbol), contract.Expiry, strings.ToUpper(contract.Right), fmt.Sprintf("%.4f", contract.Strike), strings.ToUpper(action)}, "|")
	sum := sha256.Sum256([]byte(raw))
	return bucket + ":" + hex.EncodeToString(sum[:8])
}
