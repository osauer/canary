// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stress

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

func summarizeStressPortfolioWith(in StressInput, now time.Time) StressPortfolioSummary {
	out := summarizeStressPortfolio(in.Account, in.Positions, in.MarketEvents, now)
	if in.Concentration != nil {
		c := *in.Concentration
		out.Concentration = &c
	} else {
		out.Concentration = &rpc.StressConcentration{Reason: "no Rulebook reading was supplied"}
	}
	if in.NetExposure != nil {
		n := *in.NetExposure
		n.PctNLV, n.WatchPct, n.ActPct = cloneStressFloat(n.PctNLV), cloneStressFloat(n.WatchPct), cloneStressFloat(n.ActPct)
		out.NetExposure = &n
	} else {
		out.NetExposure = &rpc.StressNetExposure{Reason: "no Rulebook reading was supplied"}
	}
	if stressNetExposureMeasured(out.NetExposure) {
		out.NetDeltaPctNLV = cloneStressFloat(out.NetExposure.PctNLV)
	}
	if in.MarginHeadroom != nil {
		h := *in.MarginHeadroom
		h.PctNLV, h.WatchPct, h.ActPct = cloneStressFloat(h.PctNLV), cloneStressFloat(h.WatchPct), cloneStressFloat(h.ActPct)
		out.MarginHeadroom = &h
	} else {
		out.MarginHeadroom = &rpc.StressMarginHeadroom{Reason: "no Rulebook reading was supplied"}
	}
	// The cushion figure and its trip are rule 19's measure and watch band;
	// without a rule 19 measurement there is neither.
	if stressMarginHeadroomMeasured(out.MarginHeadroom) {
		out.CushionPct = cloneStressFloat(out.MarginHeadroom.PctNLV)
		out.CushionTripPct = cloneStressFloat(out.MarginHeadroom.WatchPct)
	}
	return out
}

func summarizeStressPortfolio(acct rpc.AccountResult, pos rpc.PositionsResult, marketEvents rpc.MarketEventsResult, now time.Time) StressPortfolioSummary {
	out := StressPortfolioSummary{
		BaseCurrency:   acct.BaseCurrency,
		NetLiquidation: acct.NetLiquidation,
		BondRisk:       pos.BondRisk,
	}
	if acct.NetLiquidation > 0 {
		// Margin headroom is Rulebook rule 19's reading, attached by
		// summarizeStressPortfolioWith; the broker's look-ahead figure stays
		// as context only.
		out.LookAheadCushionPct = stressLookAheadCushionPct(acct)
		if acct.GrossPositionValue > 0 {
			pct := acct.GrossPositionValue / acct.NetLiquidation * 100
			out.GrossExposurePctNLV = &pct
			if pos.BondRisk != nil {
				out.GrossExcludingBondsPctNLV = new((acct.GrossPositionValue - pos.BondRisk.MarketValueBase) / acct.NetLiquidation * 100)
			}
		}
		if acct.DailyPnL != nil {
			pct := *acct.DailyPnL / acct.NetLiquidation * 100
			out.DailyPnLPct = &pct
		}
	}
	if pos.Portfolio != nil {
		// Net exposure is Rulebook rule 15's reading, attached by
		// summarizeStressPortfolioWith; the positions aggregate's net dollar
		// delta is not a second definition of it.
		if pos.Portfolio.GreeksTotal > 0 {
			out.OptionGreeks = fmt.Sprintf("%d/%d legs", pos.Portfolio.GreeksCoverage, pos.Portfolio.GreeksTotal)
		}
		// Names the aggregator could not value in base at all carry no row here;
		// the daemon names them separately, and they belong in the same gap as
		// the delta-less rows skipped below.
		unmeasured := slices.Clone(pos.Portfolio.ExposureUnmeasured)
		for _, e := range pos.Portfolio.ExposureBase {
			if e.MarketValuePctNLV != nil {
				if out.LargestExposurePct == nil || math.Abs(*e.MarketValuePctNLV) > math.Abs(*out.LargestExposurePct) {
					pct := *e.MarketValuePctNLV
					out.LargestExposurePct = &pct
					out.LargestExposure = strings.ToUpper(e.Underlying)
				}
			}
			if e.DollarDeltaBase == nil || acct.NetLiquidation <= 0 {
				if e.DollarDeltaBase == nil {
					unmeasured = append(unmeasured, e.Underlying)
				}
				continue
			}
			pct := math.Abs(*e.DollarDeltaBase) / acct.NetLiquidation * 100
			gross := pct
			if out.GrossDeltaPctNLV != nil {
				gross += *out.GrossDeltaPctNLV
			}
			out.GrossDeltaPctNLV = &gross
			if out.LargestDeltaPctNLV == nil || pct > *out.LargestDeltaPctNLV {
				out.LargestDeltaPctNLV = &pct
				out.LargestDeltaExposure = strings.ToUpper(e.Underlying)
			}
		}
		out.ExposureUnmeasured = stressUpperSorted(unmeasured)
	}
	out.ProtectionCoverage = pos.ProtectionCoverage
	out.HeldStress = heldStressSummaries(acct, pos, marketEvents, now)
	return out
}

// stressUpperSorted normalizes a disclosure name list: upper-cased, sorted, and
// free of blanks and duplicates. Nil for an empty list, so a fully measured book
// carries no field at all.
func stressUpperSorted(names []string) []string {
	var out []string
	for _, n := range names {
		if n = strings.ToUpper(strings.TrimSpace(n)); n != "" {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// stressUnmeasuredNames renders the exposure gap for one row's evidence,
// bounded so a wide book does not turn a row into a list.
func stressUnmeasuredNames(names []string) string {
	if len(names) == 0 {
		return ""
	}
	noun := "names"
	if len(names) == 1 {
		noun = "name"
	}
	shown, extra := names, ""
	if len(shown) > 3 {
		shown, extra = shown[:3], fmt.Sprintf(" +%d more", len(names)-3)
	}
	return fmt.Sprintf("%d %s unmeasured (%s%s)", len(names), noun, strings.Join(shown, ", "), extra)
}

func heldStressSummaries(acct rpc.AccountResult, pos rpc.PositionsResult, marketEvents rpc.MarketEventsResult, now time.Time) []rpc.HeldStress {
	if acct.NetLiquidation <= 0 {
		return nil
	}
	builder := newHeldStressBuilder(acct.NetLiquidation)
	builder.addPortfolioExposures(pos.Portfolio)
	builder.addUnderlyingGroups(pos.ByUnderlying)
	builder.addStockRows(pos.Stocks)
	builder.addOptionRows(stressOptionsByUnderlying(pos), now)
	return builder.rows(marketEvents)
}

type heldStressBuilder struct {
	netLiquidation float64
	rowsBySymbol   map[string]*rpc.HeldStress
	order          []string
}

func newHeldStressBuilder(netLiquidation float64) *heldStressBuilder {
	return &heldStressBuilder{
		netLiquidation: netLiquidation,
		rowsBySymbol:   map[string]*rpc.HeldStress{},
	}
}

func (b *heldStressBuilder) ensure(underlying string) *rpc.HeldStress {
	underlying = strings.ToUpper(strings.TrimSpace(underlying))
	if underlying == "" {
		return nil
	}
	if s := b.rowsBySymbol[underlying]; s != nil {
		return s
	}
	b.rowsBySymbol[underlying] = &rpc.HeldStress{Underlying: underlying}
	b.order = append(b.order, underlying)
	return b.rowsBySymbol[underlying]
}

func (b *heldStressBuilder) addPortfolioExposures(portfolio *rpc.PositionsPortfolio) {
	if portfolio == nil {
		return
	}
	for _, e := range portfolio.ExposureBase {
		s := b.ensure(e.Underlying)
		if s == nil {
			continue
		}
		stressSetFloatPtrIfNil(&s.MarketValuePctNLV, e.MarketValuePctNLV)
		if s.DeltaPctNLV == nil && e.DollarDeltaBase != nil {
			v := math.Abs(*e.DollarDeltaBase) / b.netLiquidation * 100
			s.DeltaPctNLV = &v
		}
		if s.DailyPnLPctNLV == nil && e.DailyPnLBase != nil {
			v := *e.DailyPnLBase / b.netLiquidation * 100
			s.DailyPnLPctNLV = &v
		}
	}
}

func (b *heldStressBuilder) addUnderlyingGroups(groups []rpc.PositionGroup) {
	for _, group := range groups {
		s := b.ensure(group.Underlying)
		if s == nil {
			continue
		}
		stressSetFloatPtrIfNil(&s.MarketValuePctNLV, group.GroupMarketValuePctNLV)
		if s.MarketValuePctNLV == nil && group.GroupMarketValueBase != nil {
			v := *group.GroupMarketValueBase / b.netLiquidation * 100
			s.MarketValuePctNLV = &v
		}
		if s.DeltaPctNLV == nil && group.GroupDollarDeltaBase != nil {
			v := math.Abs(*group.GroupDollarDeltaBase) / b.netLiquidation * 100
			s.DeltaPctNLV = &v
		}
		if s.DailyPnLPctNLV == nil && group.GroupDailyPnLBase != nil {
			v := *group.GroupDailyPnLBase / b.netLiquidation * 100
			s.DailyPnLPctNLV = &v
		}
		s.LiquidityFlags = stressUniqueFlags(s.LiquidityFlags, stressHeldStockLiquidityFlags(group.Stock)...)
	}
}

func (b *heldStressBuilder) addStockRows(stocks []rpc.PositionView) {
	for i := range stocks {
		stock := &stocks[i]
		s := b.ensure(stock.Symbol)
		if s == nil {
			continue
		}
		if s.MarketValuePctNLV == nil && stock.MarketValueBase != nil {
			v := *stock.MarketValueBase / b.netLiquidation * 100
			s.MarketValuePctNLV = &v
		}
		if s.DailyPnLPctNLV == nil && stock.DailyPnLBase != nil {
			v := *stock.DailyPnLBase / b.netLiquidation * 100
			s.DailyPnLPctNLV = &v
		}
		s.LiquidityFlags = stressUniqueFlags(s.LiquidityFlags, stressHeldStockLiquidityFlags(stock)...)
	}
}

func (b *heldStressBuilder) addOptionRows(optionsByUnderlying map[string][]rpc.PositionView, now time.Time) {
	optionUnderlyings := make([]string, 0, len(optionsByUnderlying))
	for underlying := range optionsByUnderlying {
		optionUnderlyings = append(optionUnderlyings, underlying)
	}
	slices.Sort(optionUnderlyings)
	for _, underlying := range optionUnderlyings {
		options := optionsByUnderlying[underlying]
		s := b.ensure(underlying)
		if s == nil {
			continue
		}
		applyHeldOptionStress(s, options, now, b.netLiquidation)
		s.LiquidityFlags = stressUniqueFlags(s.LiquidityFlags, stressHeldOptionLiquidityFlags(options)...)
	}
}

func (b *heldStressBuilder) rows(marketEvents rpc.MarketEventsResult) []rpc.HeldStress {
	out := []rpc.HeldStress{}
	for _, underlying := range b.order {
		s := b.rowsBySymbol[underlying]
		s.MarketFlags = stressHeldMarketFlags(underlying, marketEvents)
		s.MaterialReasons = heldStressMaterialReasons(*s)
		s.SignalIDs = heldStressSignalIDs(*s)
		if len(s.MaterialReasons) == 0 || len(s.SignalIDs) == 0 {
			continue
		}
		out = append(out, *s)
	}
	slices.SortStableFunc(out, func(a, b rpc.HeldStress) int {
		return cmp.Compare(heldStressSortScore(b), heldStressSortScore(a))
	})
	if len(out) > heldStressLimit {
		out = out[:heldStressLimit]
	}
	return out
}

func stressHeldMarketFlags(underlying string, events rpc.MarketEventsResult) []rpc.MarketEventFlag {
	underlying = strings.ToUpper(strings.TrimSpace(underlying))
	if underlying == "" || events.BySymbol == nil {
		return nil
	}
	out := []rpc.MarketEventFlag{}
	for _, flag := range events.BySymbol[underlying] {
		switch flag.Status {
		case rpc.MarketEventStatusActive, rpc.MarketEventStatusRecent:
			out = append(out, flag)
		}
	}
	slices.SortFunc(out, func(a, b rpc.MarketEventFlag) int {
		if c := strings.Compare(a.Symbol, b.Symbol); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func stressSetFloatPtrIfNil(dst **float64, src *float64) {
	if *dst != nil || src == nil {
		return
	}
	v := *src
	*dst = &v
}

func stressOptionsByUnderlying(pos rpc.PositionsResult) map[string][]rpc.PositionView {
	out := map[string][]rpc.PositionView{}
	if len(pos.ByUnderlying) > 0 {
		for _, group := range pos.ByUnderlying {
			underlying := strings.ToUpper(strings.TrimSpace(group.Underlying))
			if underlying == "" || len(group.Options) == 0 {
				continue
			}
			out[underlying] = append(out[underlying], group.Options...)
		}
		return out
	}
	for _, opt := range pos.Options {
		underlying := strings.ToUpper(strings.TrimSpace(opt.Symbol))
		if underlying == "" {
			continue
		}
		out[underlying] = append(out[underlying], opt)
	}
	return out
}

func applyHeldOptionStress(s *rpc.HeldStress, options []rpc.PositionView, now time.Time, nlv float64) {
	if s == nil || nlv <= 0 {
		return
	}
	var deltaAbsBase, gamma float64
	var hasDelta, hasGamma bool
	var minDTE *int
	for _, opt := range options {
		dte, ok := stressOptionDTE(opt.Expiry, now)
		if !ok || dte < 0 || dte > stressPolicy.HeldOptionNearDTE {
			continue
		}
		if minDTE == nil || dte < *minDTE {
			v := dte
			minDTE = &v
		}
		if opt.Delta != nil && opt.Underlying != nil && *opt.Underlying > 0 {
			fx := 1.0
			if opt.FXRate != nil {
				fx = *opt.FXRate
			}
			v := *opt.Delta * opt.Quantity * float64(max(opt.Multiplier, 1)) * *opt.Underlying * fx
			deltaAbsBase += math.Abs(v)
			hasDelta = true
		}
		if opt.Gamma != nil {
			gamma += *opt.Gamma * opt.Quantity * float64(max(opt.Multiplier, 1))
			hasGamma = true
		}
	}
	s.NearExpiryMinDTE = minDTE
	if hasDelta {
		pct := deltaAbsBase / nlv * 100
		s.NearExpiryDeltaPctNLV = &pct
	}
	if hasGamma {
		s.NearExpiryGamma = &gamma
	}
}

func stressHeldStockLiquidityFlags(stock *rpc.PositionView) []string {
	if stock == nil {
		return nil
	}
	flags := []string{}
	liveOrUnknown := stressPositionMarketOpenOrUnknown(*stock)
	quality := strings.ToLower(strings.TrimSpace(stock.QuoteQuality))
	switch quality {
	case "stale", "missing", "prev_close":
		flags = append(flags, "stock_quote_"+quality)
	case "wide":
		if liveOrUnknown {
			flags = append(flags, "stock_wide_quote")
		}
	}
	if stock.Stale {
		flags = append(flags, "stock_quote_stale")
	}
	if liveOrUnknown && stock.SpreadPct != nil && *stock.SpreadPct >= stressPolicy.HeldLiquidityStockSpreadPct {
		flags = append(flags, "stock_wide_spread")
	}
	return stressUniqueFlags(nil, flags...)
}

func stressPositionMarketOpenOrUnknown(p rpc.PositionView) bool {
	if p.SessionContext == nil {
		return true
	}
	return p.SessionContext.IsOpen
}

func stressHeldOptionLiquidityFlags(options []rpc.PositionView) []string {
	flags := []string{}
	for _, opt := range options {
		if stressPositionWarningHas(opt.WarningDetails, "options_closed") {
			continue
		}
		if opt.MarkOutsideBidAsk {
			flags = append(flags, "option_mark_outside_bid_ask")
		}
		if opt.OptionBid == nil || opt.OptionAsk == nil {
			flags = append(flags, "option_bid_ask_missing")
			continue
		}
		if *opt.OptionBid <= 0 || *opt.OptionAsk <= 0 || *opt.OptionAsk < *opt.OptionBid {
			flags = append(flags, "option_bid_ask_missing")
			continue
		}
		mid := (*opt.OptionBid + *opt.OptionAsk) / 2
		if mid <= 0 {
			flags = append(flags, "option_bid_ask_missing")
			continue
		}
		spreadPct := (*opt.OptionAsk - *opt.OptionBid) / mid * 100
		if spreadPct >= stressPolicy.HeldLiquidityOptionSpreadPctOfMid {
			flags = append(flags, "option_wide_spread")
		}
	}
	return stressUniqueFlags(nil, flags...)
}

func stressPositionWarningHas(details []rpc.DataWarning, code string) bool {
	code = strings.ToLower(strings.TrimSpace(code))
	for _, detail := range details {
		if strings.ToLower(strings.TrimSpace(detail.Code)) == code {
			return true
		}
	}
	return false
}

func stressOptionDTE(expiry string, now time.Time) (int, bool) {
	expiry = strings.TrimSpace(expiry)
	if expiry == "" {
		return 0, false
	}
	if now.IsZero() {
		now = time.Now()
	}
	loc := now.Location()
	var t time.Time
	var err error
	for _, layout := range []string{"20060102", "2006-01-02"} {
		t, err = time.ParseInLocation(layout, expiry, loc)
		if err == nil {
			break
		}
	}
	if err != nil {
		return 0, false
	}
	y, m, d := now.In(loc).Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	ey, em, ed := t.Date()
	end := time.Date(ey, em, ed, 0, 0, 0, 0, time.UTC)
	return int(end.Sub(start) / (24 * time.Hour)), true
}

func heldStressMaterialReasons(s rpc.HeldStress) []string {
	reasons := []string{}
	if s.MarketValuePctNLV != nil && math.Abs(*s.MarketValuePctNLV) >= stressPolicy.HeldStressMaterialPct {
		reasons = appendUniqueString(reasons, "market_value")
	}
	if s.DeltaPctNLV != nil && *s.DeltaPctNLV >= stressPolicy.HeldStressMaterialPct {
		reasons = appendUniqueString(reasons, "delta")
	}
	if s.DailyPnLPctNLV != nil && *s.DailyPnLPctNLV <= -stressPolicy.HeldUnderlyingPnLWatchPct {
		reasons = appendUniqueString(reasons, "daily_pnl")
	}
	if s.NearExpiryDeltaPctNLV != nil && *s.NearExpiryDeltaPctNLV >= stressPolicy.HeldOptionDeltaWatchPct {
		reasons = appendUniqueString(reasons, "near_expiry_option_delta")
	}
	return reasons
}

func heldStressSignalIDs(s rpc.HeldStress) []risk.SignalID {
	ids := []risk.SignalID{}
	if s.DailyPnLPctNLV != nil && *s.DailyPnLPctNLV <= -stressPolicy.HeldUnderlyingPnLWatchPct {
		ids = append(ids, risk.SignalHeldUnderlyingPnLShock)
	}
	if s.NearExpiryDeltaPctNLV != nil && *s.NearExpiryDeltaPctNLV >= stressPolicy.HeldOptionDeltaWatchPct {
		ids = append(ids, risk.SignalHeldOptionExpiryConcentration)
	}
	if len(s.LiquidityFlags) > 0 {
		ids = append(ids, risk.SignalHeldLiquidityDegraded)
	}
	return ids
}

func heldStressSortScore(s rpc.HeldStress) float64 {
	score := 0.0
	if s.MarketValuePctNLV != nil {
		score = max(score, math.Abs(*s.MarketValuePctNLV))
	}
	if s.DeltaPctNLV != nil {
		score = max(score, *s.DeltaPctNLV)
	}
	if s.NearExpiryDeltaPctNLV != nil {
		score = max(score, *s.NearExpiryDeltaPctNLV)
	}
	if s.DailyPnLPctNLV != nil && *s.DailyPnLPctNLV < 0 {
		score = max(score, math.Abs(*s.DailyPnLPctNLV)*10)
	}
	score += float64(len(s.LiquidityFlags)) * 5
	return score
}

func stressUniqueFlags(flags []string, values ...string) []string {
	for _, value := range values {
		flags = appendUniqueString(flags, value)
	}
	return flags
}

func stressLookAheadCushionPct(acct rpc.AccountResult) *float64 {
	if acct.NetLiquidation <= 0 {
		return nil
	}
	switch {
	case acct.LookAheadExcess != 0:
		return new(acct.LookAheadExcess / acct.NetLiquidation * 100)
	case acct.LookAheadMaintMargin > 0 || acct.LookAheadInitMargin > 0 || acct.LookAheadAvailable < 0:
		return new(0.0)
	default:
		return nil
	}
}
