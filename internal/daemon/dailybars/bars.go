// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package dailybars

import (
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/marketcal"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Range is the lowest low and highest high of the last n bars, or of all when
// there are fewer.
func Range(bars []ibkrlib.HistoricalBar, n int) (float64, float64) {
	if n <= 0 || len(bars) < n {
		n = len(bars)
	}
	start := len(bars) - n
	var lo, hi float64
	for _, b := range bars[start:] {
		if b.Low > 0 && (lo == 0 || b.Low < lo) {
			lo = b.Low
		}
		if b.High > hi {
			hi = b.High
		}
	}
	return lo, hi
}

// AverageVolume is the mean volume of those of the last n bars that traded.
func AverageVolume(bars []ibkrlib.HistoricalBar, n int) int64 {
	if n <= 0 || len(bars) < n {
		n = len(bars)
	}
	start := len(bars) - n
	var sum int64
	var count int64
	for _, b := range bars[start:] {
		if b.Volume <= 0 {
			continue
		}
		sum += b.Volume
		count++
	}
	if count == 0 {
		return 0
	}
	return sum / count
}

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
		market, ok := briefview.VenueMarket(venue)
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
