// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"fmt"
	"math"

	"github.com/osauer/canary/v5/internal/rpc"
)

// Summaries counts what of the chain is quoted, modelled and liquid.
func Summaries(res *rpc.ChainResult, wantCalls, wantPuts bool) (*rpc.ChainTradableSummary, *rpc.ChainLiquiditySummary) {
	if res == nil {
		return nil, nil
	}
	tradable := &rpc.ChainTradableSummary{}
	regularOptionsClosed := res.DataType == rpc.MarketDataClosed
	feedLooksLive := res.FeedType == rpc.MarketDataLive || (res.FeedType == "" && res.DataType == rpc.MarketDataLive)
	forceStaleQuotes := res.SessionState == rpc.SessionClosed.String() && !feedLooksLive
	var nearestCall, nearestPut, minSpread, atmLive *rpc.ChainLegSummary
	nearestCallDist, nearestPutDist, minSpreadPct := math.MaxFloat64, math.MaxFloat64, math.MaxFloat64

	observe := func(row rpc.ChainStrike, right string, bid, ask, last *float64, oi *int64, delta *float64, dataStatus string) {
		tradable.TotalLegs++
		if oi != nil {
			tradable.OICoveredLegs++
		}
		switch dataStatus {
		case "quoted":
			if forceStaleQuotes {
				tradable.StaleLegs++
			}
		case "prev_close":
			tradable.StaleLegs++
		case "model_only":
			tradable.ModelOnlyLegs++
		case "subscribe_error":
			tradable.SubscribeErrorLegs++
		case "no_quote", "unavailable", StatusLineBusy:
			tradable.NoQuoteLegs++
		}

		hasBid := bid != nil && *bid > 0
		hasAsk := ask != nil && *ask > 0
		if forceStaleQuotes {
			return
		}
		if hasBid != hasAsk {
			tradable.OneSidedLiveLegs++
		}
		if !hasBid || !hasAsk {
			return
		}
		tradable.LiveBidAskLegs++
		mid := (*bid + *ask) / 2
		spread := *ask - *bid
		spreadPct := 0.0
		if mid > 0 {
			spreadPct = spread / mid
		}
		leg := &rpc.ChainLegSummary{
			Right:     right,
			Strike:    row.Strike,
			Bid:       *bid,
			Ask:       *ask,
			Mid:       mid,
			Spread:    spread,
			SpreadPct: spreadPct,
			OI:        oi,
			Delta:     delta,
		}
		dist := math.Abs(row.Strike - res.Spot)
		if right == "C" && dist < nearestCallDist {
			nearestCall = leg
			nearestCallDist = dist
		}
		if right == "P" && dist < nearestPutDist {
			nearestPut = leg
			nearestPutDist = dist
		}
		if spreadPct < minSpreadPct {
			minSpread = leg
			minSpreadPct = spreadPct
		}
		if row.IsATM && (atmLive == nil || spreadPct < atmLive.SpreadPct) {
			atmLive = leg
		}
	}

	for _, row := range res.Strikes {
		if wantCalls {
			observe(row, "C", row.CallBid, row.CallAsk, row.CallLast, row.CallOI, row.CallDelta, row.CallDataStatus)
		}
		if wantPuts {
			observe(row, "P", row.PutBid, row.PutAsk, row.PutLast, row.PutOI, row.PutDelta, row.PutDataStatus)
		}
	}
	if tradable.TotalLegs > 0 {
		tradable.OICoveragePct = float64(tradable.OICoveredLegs) / float64(tradable.TotalLegs)
	}
	tradable.OptionsTradable = tradable.LiveBidAskLegs > 0
	if !tradable.OptionsTradable {
		switch {
		case regularOptionsClosed || forceStaleQuotes:
			tradable.FeedGap = "stale_close_only"
		case tradable.SubscribeErrorLegs > 0:
			tradable.FeedGap = "unknown_feed_gap"
		case tradable.TotalLegs > 0:
			tradable.FeedGap = "thin_contract"
		default:
			tradable.FeedGap = "unknown_feed_gap"
		}
	}

	liquidity := &rpc.ChainLiquiditySummary{
		LiquidityGrade:           "untradable",
		NearestLiveCall:          nearestCall,
		NearestLivePut:           nearestPut,
		MinSpreadLiveStrike:      minSpread,
		OICoveragePct:            tradable.OICoveragePct,
		RecommendedStructureHint: "untradable_chain",
	}
	if atmLive != nil {
		v := atmLive.SpreadPct
		liquidity.ATMSpreadPct = &v
	}
	switch {
	case tradable.LiveBidAskLegs == 0:
		// Defaults already express the state.
	case liquidity.ATMSpreadPct != nil && *liquidity.ATMSpreadPct <= 0.15 && nearestCall != nil:
		liquidity.LiquidityGrade = "good"
		liquidity.RecommendedStructureHint = "calls_ok"
	case minSpread != nil && minSpread.SpreadPct <= 0.25:
		liquidity.LiquidityGrade = "fair"
		liquidity.RecommendedStructureHint = "shares_or_spreads"
	default:
		liquidity.LiquidityGrade = "poor"
		liquidity.RecommendedStructureHint = "stock_only"
	}
	return tradable, liquidity
}

// Warnings says in words what the chain is not fit for.
func Warnings(res *rpc.ChainResult, wantCalls, wantPuts bool) []rpc.DataWarning {
	if res == nil {
		return nil
	}
	out := SpotWarning(res.Symbol, Spot{
		Price:  res.Spot,
		Source: res.SpotSource,
		AsOf:   res.SpotAsOf,
	})
	if res.DataType == rpc.MarketDataClosed {
		out = append(out, rpc.DataWarning{
			Code:     "options_closed",
			Scope:    res.Symbol,
			Severity: "info",
			Message:  "The regular U.S. listed-options data surface is outside RTH.",
			Impact:   "SPX/VIX extended or curb trading may still exist, but this response should be treated as closed-session context unless live bid/ask, OI, and IV fields landed.",
			Action:   "Retry during 09:30-16:00 ET for the most complete executable quote/OI/IV surface; compare TWS if you expect extended-session quotes.",
		})
	}
	if res.TradableSummary != nil && !res.TradableSummary.OptionsTradable {
		action := "Retry during RTH or compare against TWS option-chain display and market-data subscriptions."
		if res.TradableSummary.FeedGap == "thin_contract" {
			action = "Treat this as stock-only unless a wider chain request finds live two-sided strikes."
		}
		out = append(out, rpc.DataWarning{
			Code:     "no_live_option_bid_ask",
			Scope:    res.Symbol,
			Severity: "data_quality",
			Message:  "No requested option legs returned live two-sided bid/ask quotes.",
			Impact:   "The displayed chain is not executable for trade-structure selection.",
			Action:   action,
		})
	}
	var prevCloseOnly, modelOnly, missingOI, missingIV int
	for _, row := range res.Strikes {
		if wantCalls {
			if row.CallDataStatus == "prev_close" {
				prevCloseOnly++
			}
			if row.CallDataStatus == "model_only" {
				modelOnly++
			}
			if row.CallOIStatus == "unavailable" {
				missingOI++
			}
			if row.CallIVStatus == "unavailable" {
				missingIV++
			}
		}
		if wantPuts {
			if row.PutDataStatus == "prev_close" {
				prevCloseOnly++
			}
			if row.PutDataStatus == "model_only" {
				modelOnly++
			}
			if row.PutOIStatus == "unavailable" {
				missingOI++
			}
			if row.PutIVStatus == "unavailable" {
				missingIV++
			}
		}
	}
	if prevCloseOnly > 0 {
		out = append(out, rpc.DataWarning{
			Code:     "prev_close_legs",
			Scope:    res.Symbol,
			Severity: "data_quality",
			Message:  fmt.Sprintf("%d option legs used prior-session close as the only price anchor.", prevCloseOnly),
			Impact:   "The leg has price context but no executable bid/ask/last quote within the fill window.",
			Action:   "Use call_prev_close/put_prev_close only as stale context, not a live fill price.",
		})
	}
	if modelOnly > 0 {
		out = append(out, rpc.DataWarning{
			Code:     "model_only_legs",
			Scope:    res.Symbol,
			Severity: "data_quality",
			Message:  fmt.Sprintf("%d option legs returned model data without bid/ask/last.", modelOnly),
			Impact:   "IV/delta may be usable for context, but the legs were not quotable within the fill window.",
		})
	}
	if missingOI > 0 {
		out = append(out, rpc.DataWarning{
			Code:     "oi_unavailable",
			Scope:    res.Symbol,
			Severity: "data_quality",
			Message:  fmt.Sprintf("Open interest was unavailable for %d option legs.", missingOI),
			Impact:   "Liquidity and gamma filters should not assume missing OI is zero.",
		})
	}
	if missingIV > 0 {
		out = append(out, rpc.DataWarning{
			Code:     "iv_unavailable",
			Scope:    res.Symbol,
			Severity: "data_quality",
			Message:  fmt.Sprintf("Implied volatility was unavailable for %d option legs.", missingIV),
			Impact:   "The gateway did not deliver a model fit for those strikes within the chain budget.",
		})
	}
	return out
}
