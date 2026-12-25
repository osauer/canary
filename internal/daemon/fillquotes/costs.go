// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fillquotes

import (
	"math"
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// Costs folds retained records into the report: per fill the
// half-spread against the quote's mid, totals by month, source and class,
// and the coverage of usable quotes.
func Costs[A comparable](records []rpc.FillQuoteRecord, month, mode string, clientID int, poll Poll[A], polling bool, now time.Time) rpc.ReportingCostsResult {
	result := rpc.ReportingCostsResult{
		SchemaVersion: rpc.ReportingCostsSchemaVersion, AsOf: now.UTC(), Month: month, Mode: strings.ToLower(strings.TrimSpace(mode)),
		ByMonth: []rpc.CostTotal{}, BySource: []rpc.CostTotal{}, ByClass: []rpc.CostTotal{}, Fills: []rpc.CostFill{},
	}
	mixedBase := false
	byMonth, bySource, byClass := map[string]*rpc.CostTotal{}, map[string]*rpc.CostTotal{}, map[string]*rpc.CostTotal{}
	for _, rec := range records {
		key := rec.ExecTime.UTC().Format("2006-01")
		if rec.ExecTime.IsZero() {
			key = rec.ObservedAt.UTC().Format("2006-01")
		}
		if month != "" && key != month {
			continue
		}
		if base := strings.ToUpper(strings.TrimSpace(rec.BaseCurrency)); base != "" {
			if result.BaseCurrency != "" && result.BaseCurrency != base {
				mixedBase = true
			}
			result.BaseCurrency = base
		}
		fill := CostOf(rec)
		result.Fills = append(result.Fills, fill)
		result.Coverage.Fills++
		if fill.Quote.Status == rpc.FillQuoteQuoted {
			result.Coverage.Quoted++
		} else {
			result.Coverage.Unknown++
		}
		for _, bucket := range []struct {
			into map[string]*rpc.CostTotal
			key  string
		}{{byMonth, key}, {bySource, fill.Source}, {byClass, fill.Class}} {
			total := bucket.into[bucket.key]
			if total == nil {
				total = &rpc.CostTotal{Key: bucket.key}
				bucket.into[bucket.key] = total
			}
			total.Fills++
			if fill.Status != rpc.CostFillMeasured {
				total.Unknown++
				continue
			}
			total.Measured++
			if fill.HalfSpreadBase == nil {
				total.Unconverted++
				continue
			}
			found := false
			for i := range total.ByCurrency {
				if total.ByCurrency[i].Currency == fill.BaseCurrency {
					total.ByCurrency[i].HalfSpreadBase += *fill.HalfSpreadBase
					found = true
					break
				}
			}
			if !found {
				total.ByCurrency = append(total.ByCurrency, rpc.CostCurrencyAmount{Currency: fill.BaseCurrency, HalfSpreadBase: *fill.HalfSpreadBase})
			}
		}
	}
	if mixedBase {
		result.BaseCurrency = ""
	}
	for _, groups := range []map[string]*rpc.CostTotal{byMonth, bySource, byClass} {
		for _, total := range groups {
			sort.Slice(total.ByCurrency, func(i, j int) bool { return total.ByCurrency[i].Currency < total.ByCurrency[j].Currency })
			// Old scalar fields are populated only for an unambiguous report unit.
			if result.BaseCurrency != "" && len(total.ByCurrency) == 1 {
				total.HalfSpreadBase = new(total.ByCurrency[0].HalfSpreadBase)
			}
		}
	}
	sort.SliceStable(result.Fills, func(i, j int) bool {
		if !result.Fills[i].At.Equal(result.Fills[j].At) {
			return result.Fills[i].At.Before(result.Fills[j].At)
		}
		return result.Fills[i].ExecID < result.Fills[j].ExecID
	})
	if result.Coverage.Fills > 0 {
		result.Coverage.Ratio = new(float64(result.Coverage.Quoted) / float64(result.Coverage.Fills))
	}
	result.ByMonth, result.BySource, result.ByClass = sortedCostTotals(byMonth), sortedCostTotals(bySource), sortedCostTotals(byClass)
	result.Observation = rpc.ExecutionObservation{
		Polling: polling, IntervalSeconds: int(PollEvery / time.Second),
		LastPollAt: poll.At.UTC(), LastPollComplete: poll.Complete, LastPollExecutions: poll.Executions, LastPollError: poll.Err,
	}
	visibility := Visibility(clientID, poll)
	result.Observation.Visibility, result.Observation.ProvenAt, result.Observation.Action = visibility.Visibility, visibility.ProvenAt, visibility.Action
	return result
}

func sortedCostTotals(totals map[string]*rpc.CostTotal) []rpc.CostTotal {
	out := make([]rpc.CostTotal, 0, len(totals))
	for _, total := range totals {
		out = append(out, *total)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// CostOf measures one fill: half-spread paid = (fill − mid) ×
// side sign × quantity × multiplier, positive when the fill sat on the far
// side of the mid. Anything it cannot prove leaves the fill unknown with the
// first failing condition.
func CostOf(rec rpc.FillQuoteRecord) rpc.CostFill {
	fill := rpc.CostFill{
		ExecID: rec.ExecID, Source: rec.Source, At: rec.ExecTime.UTC(), Symbol: rec.Contract.Symbol, LocalSymbol: rec.Contract.LocalSymbol,
		SecType: rec.Contract.SecType, Class: costClass(rec.Contract.SecType), Side: rec.Side, Quantity: rec.Quantity, Price: rec.Price,
		Currency: rec.Contract.Currency, BaseCurrency: strings.ToUpper(strings.TrimSpace(rec.BaseCurrency)), Quote: rec.Quote, FXRate: rec.FXRate, Status: rpc.CostFillUnknown,
	}
	if rec.ExecTime.IsZero() {
		fill.At = rec.ObservedAt.UTC()
	}
	multiplier, multiplierKnown := costMultiplier(fill.Class, rec.Contract.Multiplier)
	if multiplierKnown {
		fill.Multiplier = multiplier
	}
	sign := 0.0
	switch rec.Side {
	case rpc.OrderActionBuy:
		sign = 1
	case rpc.OrderActionSell:
		sign = -1
	}
	switch {
	case rec.Quote.Mid == nil:
		fill.Reason = rec.Quote.Reason
		if fill.Reason == "" {
			fill.Reason = "quote_unavailable"
		}
		return fill
	case rec.Quote.DataType != rpc.MarketDataLive:
		fill.Reason = "quote_not_live: " + nonEmptyString(rec.Quote.DataType, "unknown")
	case !(rec.Price > 0) || math.IsInf(rec.Price, 0):
		fill.Reason = "fill_price_unknown"
	case !(rec.Quantity > 0) || math.IsInf(rec.Quantity, 0):
		fill.Reason = "fill_quantity_unknown"
	case sign == 0:
		fill.Reason = "fill_side_unknown"
	case !multiplierKnown:
		fill.Reason = "multiplier_unknown"
	}
	if fill.Reason != "" {
		return fill
	}
	half := (rec.Price - *rec.Quote.Mid) * sign * rec.Quantity * multiplier
	fill.HalfSpread = &half
	if rec.FXRate != nil && *rec.FXRate > 0 && fill.BaseCurrency != "" {
		fill.HalfSpreadBase = new(half * *rec.FXRate)
	} else {
		fill.FXRate = nil
	}
	fill.Status = rpc.CostFillMeasured
	return fill
}

func costClass(secType string) string {
	switch strings.ToUpper(strings.TrimSpace(secType)) {
	case "STK", "ETF":
		return rpc.CostClassStock
	case "OPT", "FOP":
		return rpc.CostClassOption
	case "BOND", "BILL":
		return rpc.CostClassBond
	case "CASH":
		return rpc.CostClassFX
	case "FUT":
		return rpc.CostClassFuture
	default:
		return rpc.CostClassOther
	}
}

// costMultiplier is the money per one price point and one unit: 1 for stock
// and currency, the contract multiplier for options and futures, and 0.01
// for bonds, whose IBKR prices are per 100 of face.
func costMultiplier(class string, multiplier int) (float64, bool) {
	switch class {
	case rpc.CostClassStock, rpc.CostClassFX:
		return 1, true
	case rpc.CostClassBond:
		return 0.01, true
	case rpc.CostClassOption, rpc.CostClassFuture:
		if multiplier > 0 {
			return float64(multiplier), true
		}
		return 0, false
	default:
		return 0, false
	}
}
