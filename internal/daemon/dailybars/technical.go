// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package dailybars

import (
	"math"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// TechnicalRow is one symbol's technical read; what the bars cannot support
// stays nil and is named in MissingReasons.
func TechnicalRow(symbol string, bars []ibkrlib.HistoricalBar, bench63, bench126 *float64, asOf time.Time) rpc.TechnicalRow {
	row := rpc.TechnicalRow{
		Symbol: symbol,
		Bars:   len(bars),
		AsOf:   asOf,
	}
	latest, ok := Latest(bars)
	if !ok {
		row.TrendState = "insufficient_data"
		row.DataQuality = "insufficient_data"
		row.MissingReasons = []string{"price_unavailable", "insufficient_history"}
		return row
	}
	row.Price = ibkrpoll.Positive(latest.Close)
	row.PriceAsOf = date(latest)
	row.SMA50 = movingAverage(bars, 50)
	row.SMA200 = movingAverage(bars, 200)
	row.Return21D = periodReturn(bars, 21)
	row.Return63D = periodReturn(bars, 63)
	row.Return126D = periodReturn(bars, 126)
	row.BenchmarkReturn63D = bench63
	row.BenchmarkReturn126D = bench126
	if row.Price != nil && row.SMA50 != nil && *row.SMA50 > 0 {
		v := (*row.Price - *row.SMA50) / *row.SMA50
		row.PctAbove50DMA = &v
	}
	if row.Price != nil && row.SMA200 != nil && *row.SMA200 > 0 {
		v := (*row.Price - *row.SMA200) / *row.SMA200
		row.PctAbove200DMA = &v
	}
	if row.Return63D != nil && bench63 != nil {
		v := *row.Return63D - *bench63
		row.RS63D = &v
	}
	if row.Return126D != nil && bench126 != nil {
		v := *row.Return126D - *bench126
		row.RS126D = &v
	}
	if atr := AverageTrueRange(bars, 14); atr > 0 {
		row.ATR14 = &atr
		if row.Price != nil && *row.Price > 0 {
			v := atr / *row.Price
			row.ATRPct = &v
		}
	}
	liq := MeasureLiquidity(bars)
	row.AvgVolume20D = liq.AvgVolume
	row.AvgDollarVolume20D = liq.AvgDollarVolume
	row.LiquiditySampleDays = liq.SampleDays
	row.TrendState = trendState(row)
	row.MissingReasons = missingReasons(row)
	row.DataQuality = dataQuality(row)
	return row
}

func movingAverage(bars []ibkrlib.HistoricalBar, n int) *float64 {
	if n <= 0 || len(bars) < n {
		return nil
	}
	var sum float64
	var count int
	for _, b := range bars[len(bars)-n:] {
		if b.Close <= 0 {
			continue
		}
		sum += b.Close
		count++
	}
	if count != n {
		return nil
	}
	v := sum / float64(count)
	return &v
}

func periodReturn(bars []ibkrlib.HistoricalBar, n int) *float64 {
	if n <= 0 || len(bars) <= n {
		return nil
	}
	last := bars[len(bars)-1].Close
	prev := bars[len(bars)-1-n].Close
	if last <= 0 || prev <= 0 {
		return nil
	}
	v := last/prev - 1
	return &v
}

// AverageTrueRange is the mean true range of the last n bars, zero when any of
// them lacks a price.
func AverageTrueRange(bars []ibkrlib.HistoricalBar, n int) float64 {
	if n <= 0 || len(bars) <= n {
		return 0
	}
	start := len(bars) - n
	var sum float64
	var count int
	for i := start; i < len(bars); i++ {
		high, low, prevClose := bars[i].High, bars[i].Low, bars[i-1].Close
		if high <= 0 || low <= 0 || prevClose <= 0 {
			continue
		}
		tr := max(high-low, math.Abs(high-prevClose), math.Abs(low-prevClose))
		sum += tr
		count++
	}
	if count != n {
		return 0
	}
	return sum / float64(count)
}

func trendState(row rpc.TechnicalRow) string {
	if row.Price == nil || row.SMA50 == nil || row.SMA200 == nil {
		return "insufficient_data"
	}
	if *row.Price < *row.SMA200 {
		return "broken"
	}
	if row.PctAbove200DMA != nil && *row.PctAbove200DMA > 0.35 {
		return "extended"
	}
	if *row.Price > *row.SMA50 && *row.SMA50 > *row.SMA200 {
		return "uptrend"
	}
	return "recovering"
}

func missingReasons(row rpc.TechnicalRow) []string {
	var missing []string
	if row.Price == nil {
		missing = append(missing, "price_unavailable")
	}
	if row.SMA50 == nil {
		missing = append(missing, "sma_50_unavailable")
	}
	if row.SMA200 == nil {
		missing = append(missing, "sma_200_unavailable")
	}
	if row.Return63D == nil {
		missing = append(missing, "return_63d_unavailable")
	}
	if row.Return126D == nil {
		missing = append(missing, "return_126d_unavailable")
	}
	if row.BenchmarkReturn63D == nil {
		missing = append(missing, "benchmark_return_63d_unavailable")
	}
	if row.BenchmarkReturn126D == nil {
		missing = append(missing, "benchmark_return_126d_unavailable")
	}
	if row.ATR14 == nil {
		missing = append(missing, "atr_14_unavailable")
	}
	if row.AvgDollarVolume20D == nil {
		missing = append(missing, "avg_dollar_volume_20d_unavailable")
	}
	return missing
}

func dataQuality(row rpc.TechnicalRow) string {
	if row.Error != "" {
		return "error"
	}
	if row.Price == nil || row.Bars < 50 {
		return "insufficient_data"
	}
	if len(row.MissingReasons) > 0 {
		return "partial"
	}
	return "ok"
}
