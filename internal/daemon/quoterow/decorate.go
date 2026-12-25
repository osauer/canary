// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quoterow

import (
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Decorate works out everything a quote derives from its raw fields: the
// selected price, its source, clock and change, and the quality, staleness and
// warnings a reader needs.
func Decorate(q *rpc.Quote, market marketcal.Market) {
	if q == nil {
		return
	}
	feedType := q.DataType
	if q.RegularClose == nil && q.PrevClose != nil && isStockLike(q) && marketIsOpen(q, market) {
		q.RegularClose = q.PrevClose
		q.RegularCloseAt = previousClose(market, q.AsOf)
	}
	q.QuotePrice, q.QuotePriceSource = currentQuotePrice(q)
	q.QuotePriceAt = priceTimeForSource(q, q.QuotePriceSource, q.QuotePrice, market)
	if q.RegularClose != nil && q.PriorRegularClose != nil {
		q.RegularChange, q.RegularChangePct = changeFrom(q.RegularClose, q.PriorRegularClose)
	}
	if q.RegularClose != nil && q.QuotePrice != nil {
		q.QuoteChange, q.QuoteChangePct = changeFrom(q.QuotePrice, q.RegularClose)
	}
	q.Price, q.PriceSource = CurrentPrice(q)
	if q.QuotePrice != nil && q.RegularClose != nil {
		q.PrevClose = q.RegularClose
	} else if q.PriceSource == "historical_close" && q.PriorRegularClose != nil {
		q.PrevClose = q.PriorRegularClose
	}
	q.Change, q.ChangePct = changeFrom(q.Price, q.PrevClose)
	q.PriceAt = priceTime(q, market)
	if stale, reason := Staleness(q, market); stale {
		q.Stale = true
		q.StaleReason = reason
	}
	q.DataType = EffectiveDataType(q, market, feedType)
	if feedType != "" && feedType != q.DataType {
		q.FeedType = feedType
	} else {
		q.FeedType = ""
	}
	q.PriceAsOf = PriceAsOfLabel(q, market)
	q.QuotePriceAsOf = AsOfLabel(q, market, q.QuotePriceAt, q.QuotePriceSource, q.DataType)
	q.SpreadPct = spreadPercent(q)
	q.VolumePhase = volumePhaseOf(q, market)
	q.QuoteQuality = Quality(q, market)
	q.Indicative = isIndicative(q, market)
	q.WarningDetails = Warnings(q, market)
}

// EffectiveDataType is the label the selected price deserves, which is not
// always the feed's.
func EffectiveDataType(q *rpc.Quote, market marketcal.Market, feedType string) string {
	if q == nil || q.Price == nil {
		return feedType
	}
	if q.PriceSource == "prev_close" || q.PriceSource == "historical_close" {
		return rpc.MarketDataPrevClose
	}
	if feedType == rpc.MarketDataDelayed || feedType == rpc.MarketDataDelayedFrozen {
		return feedType
	}
	session := sessionFor(q, market)
	if session != nil {
		if pricedAtClose(q, *session) && !session.IsOpen {
			return rpc.MarketDataFrozen
		}
	}
	if q.Stale {
		return rpc.MarketDataFrozen
	}
	if feedType != "" {
		return feedType
	}
	return rpc.MarketDataUnknown
}

// Quality grades the selected price: missing, prev_close, stale, wide,
// indicative or firm.
func Quality(q *rpc.Quote, market marketcal.Market) string {
	if q == nil || q.Price == nil {
		return "missing"
	}
	if q.DataType == rpc.MarketDataPrevClose {
		return "prev_close"
	}
	if q.Stale {
		return "stale"
	}
	if spreadIsWide(q) {
		return "wide"
	}
	if isOffHours(q, market) || HasDelayedFeed(q) {
		return "indicative"
	}
	return "firm"
}

func isIndicative(q *rpc.Quote, market marketcal.Market) bool {
	if q == nil {
		return false
	}
	return isOffHours(q, market) || spreadIsWide(q) || q.DataType == rpc.MarketDataPrevClose ||
		(q.Price != nil && HasDelayedFeed(q))
}

func spreadIsWide(q *rpc.Quote) bool {
	return q != nil && q.SpreadPct != nil && *q.SpreadPct > 2
}

// Warnings says in words what a reader must know about the selected price.
func Warnings(q *rpc.Quote, market marketcal.Market) []rpc.DataWarning {
	if q == nil {
		return nil
	}
	var out []rpc.DataWarning
	scope := q.Symbol
	if scope == "" {
		scope = q.Contract.Symbol
	}
	switch q.DataType {
	case rpc.MarketDataPrevClose:
		out = append(out, rpc.DataWarning{
			Code:     "selected_price_prev_close",
			Scope:    scope,
			Severity: "data_quality",
			Message:  "Selected price is from a prior regular-session close.",
			Impact:   "Do not treat bid/ask/last context as a fresh regular-session trade signal.",
			Action:   "Retry during the regular session or use quote_quality/spread_pct as a gate.",
		})
	case rpc.MarketDataFrozen, rpc.MarketDataDelayedFrozen:
		if isOffHours(q, market) {
			out = append(out, rpc.DataWarning{
				Code:     "selected_price_closed_session",
				Scope:    scope,
				Severity: "info",
				Message:  "Selected price is from a closed regular session.",
				Impact:   "The value is suitable as stale context, not as an executable quote.",
			})
		}
	}
	// The feed is the disclosure: an index has no session calendar to call a
	// delayed value off-hours, and an in-session delayed stock is not current.
	if q.Price != nil && HasDelayedFeed(q) {
		out = append(out, rpc.DataWarning{
			Code:     "delayed_feed",
			Scope:    scope,
			Severity: "data_quality",
			Message:  "Selected price comes from IBKR's delayed market-data feed, not a real-time quote.",
			Impact:   "Delayed values lag the market and delayed-frozen values repeat the last delayed observation; treat the price as context, not as executable.",
			Action:   "Label the price delayed. This warning clears once IBKR serves the instrument from its real-time feed.",
		})
	}
	if spreadIsWide(q) {
		out = append(out, rpc.DataWarning{
			Code:     "wide_spread",
			Scope:    scope,
			Severity: "data_quality",
			Message:  "Bid/ask spread is wide.",
			Impact:   "Liquidity gates should treat this as indicative until quotes tighten.",
			Action:   "Check spread_pct and retry during regular trading hours.",
		})
	}
	if isOffHours(q, market) {
		out = append(out, rpc.DataWarning{
			Code:     "off_hours_quote",
			Scope:    scope,
			Severity: "info",
			Message:  "Market is outside its regular session.",
			Impact:   "Quotes and volume may be thin, partial, or carried from the prior session.",
		})
	}
	return out
}

// HasDelayedFeed reports a quote that came over IBKR's delayed feed.
func HasDelayedFeed(q *rpc.Quote) bool {
	return q != nil && (q.DataType == rpc.MarketDataDelayed || q.DataType == rpc.MarketDataDelayedFrozen || q.FeedType == rpc.MarketDataDelayed || q.FeedType == rpc.MarketDataDelayedFrozen)
}

// staleAfter bounds a price's age during market hours.
const staleAfter = 15 * time.Minute

// delayedFeedLag is how far IBKR's delayed feed trails the market: 15
// to 20 minutes by venue (docs/docs/understand/market-data.md). A delayed
// price carries its trade time, so it is held to staleAfter only beyond
// that lag; otherwise every ordinary delayed print would read stale.
const delayedFeedLag = 20 * time.Minute

// Staleness reports whether the price is too old for an open market, and why.
func Staleness(q *rpc.Quote, market marketcal.Market) (bool, string) {
	if q == nil || !marketIsOpen(q, market) {
		return false, ""
	}
	if q.PriceSource == "prev_close" {
		return true, "market is open but only previous close is available"
	}
	if q.DataType == rpc.MarketDataFrozen || q.DataType == rpc.MarketDataDelayedFrozen {
		return true, "market is open but quote data is frozen"
	}
	if q.PriceAt.IsZero() || q.AsOf.IsZero() {
		return false, ""
	}
	limit, feed := staleAfter, ""
	if HasDelayedFeed(q) {
		limit, feed = staleAfter+delayedFeedLag, "delayed "
	}
	if age := q.AsOf.Sub(q.PriceAt); age > limit {
		return true, fmt.Sprintf("%sprice timestamp is %s old during market hours", feed, FormatAge(age))
	}
	return false, ""
}

// FormatAge renders an age to the minute, or to the second below one.
func FormatAge(d time.Duration) string {
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	d = d.Round(time.Minute)
	h := d / time.Hour
	m := (d % time.Hour) / time.Minute
	if h > 0 && m > 0 {
		return fmt.Sprintf("%dh%dm", h, m)
	}
	if h > 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dm", m)
}
