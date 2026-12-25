// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package dailybars

import (
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// date returns the bar's date as YYYY-MM-DD. IBKR's daily bar dates arrive
// as YYYYMMDD strings; the parsed Time field is best-effort.
func date(b ibkrlib.HistoricalBar) string {
	if !b.Time.IsZero() {
		return b.Time.Format("2006-01-02")
	}
	if len(b.Date) == 8 {
		return b.Date[:4] + "-" + b.Date[4:6] + "-" + b.Date[6:8]
	}
	return b.Date
}

// Settled drops daily bars dated after today on the listing's own
// calendar. IBKR can date a bar for a session not yet opened: a Tokyo listing
// read through SMART on a Saturday has ended with a thin bar dated the Monday,
// presumably Friday night's trading booked to the next business
// day. As a daily close it would be a price from a day that has not happened,
// and it would move every average and range built on it. A venue with no
// calendar here is judged by the earliest clock on earth, which no exchange is
// ahead of.
func Settled(bars []ibkrlib.HistoricalBar, exchange, primary string, now time.Time) []ibkrlib.HistoricalBar {
	today := now.In(time.FixedZone("UTC+14", 14*60*60)).Format(time.DateOnly)
	for _, venue := range []string{primary, exchange} {
		market, ok := marketcal.VenueMarket(venue)
		if !ok {
			continue
		}
		if session, err := marketcal.New().SessionAt(market, now); err == nil {
			today = session.Date
		}
		break
	}
	end := len(bars)
	for end > 0 && date(bars[end-1]) > today {
		end--
	}
	return bars[:end]
}

// Latest is the newest bar with a close.
func Latest(bars []ibkrlib.HistoricalBar) (ibkrlib.HistoricalBar, bool) {
	for _, bar := range slices.Backward(bars) {
		if bar.Close > 0 {
			return bar, true
		}
	}
	return ibkrlib.HistoricalBar{}, false
}

// Liquidity20D is the traded volume of up to twenty sessions; nil averages mean
// none of them traded.
type Liquidity20D struct {
	AvgVolume       *int64
	AvgDollarVolume *float64
	SampleDays      int
	AsOf            time.Time
}

// MeasureLiquidity averages volume and dollar volume over the last twenty bars.
func MeasureLiquidity(bars []ibkrlib.HistoricalBar) Liquidity20D {
	const n = 20
	start := max(len(bars)-n, 0)
	var volumeSum int64
	var dollarSum float64
	var count int
	var asOf time.Time
	for _, b := range bars[start:] {
		if b.Close <= 0 || b.Volume <= 0 {
			continue
		}
		volumeSum += b.Volume
		dollarSum += b.Close * float64(b.Volume)
		count++
		if !b.Time.IsZero() {
			asOf = b.Time
		}
	}
	if count == 0 {
		return Liquidity20D{}
	}
	avgVol := volumeSum / int64(count)
	avgDollar := dollarSum / float64(count)
	return Liquidity20D{
		AvgVolume:       &avgVol,
		AvgDollarVolume: &avgDollar,
		SampleDays:      count,
		AsOf:            asOf,
	}
}

// AverageClose returns the simple average of the last N daily closes
// from a bars slice (oldest-first). Returns 0 if the slice has
// fewer than N rows so the caller can distinguish "computed" from
// "insufficient data."
func AverageClose(bars []ibkrlib.HistoricalBar, n int) float64 {
	if len(bars) < n {
		return 0
	}
	sum := 0.0
	tail := bars[len(bars)-n:]
	for _, b := range tail {
		sum += b.Close
	}
	return sum / float64(n)
}

// HighestHigh returns the largest High over the last N daily bars
// (oldest-first). If the slice has fewer than N rows the whole slice
// is scanned — partial data is still useful for the 52w-high fallback
// where the indicator needs a best-effort upper bound. Returns 0 only
// on an empty slice.
func HighestHigh(bars []ibkrlib.HistoricalBar, n int) float64 {
	if len(bars) == 0 {
		return 0
	}
	tail := bars
	if len(bars) > n {
		tail = bars[len(bars)-n:]
	}
	hi := 0.0
	for _, b := range tail {
		if b.High > hi {
			hi = b.High
		}
	}
	return hi
}
