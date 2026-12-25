// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package dailybars

import (
	"strings"
	"testing"
	"time"

	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func listingBar(date string, close float64) ibkrlib.HistoricalBar {
	at, err := time.ParseInLocation(time.DateOnly, date, time.UTC)
	if err != nil {
		panic(err)
	}
	return ibkrlib.HistoricalBar{Date: strings.ReplaceAll(date, "-", ""), Time: at, Open: close, High: close, Low: close, Close: close, Volume: 1000}
}

// IBKR's daily series for a Tokyo listing read through SMART on a Saturday ends
// with a thin bar dated the coming Monday. It is not a close yet, on the
// listing's own calendar, until that Monday begins in Tokyo.
func TestSettledDailyBarsDropABarDatedAfterTheListingsToday(t *testing.T) {
	berlin := time.FixedZone("CET", 60*60)
	bars := []ibkrlib.HistoricalBar{listingBar("2026-11-05", 100), listingBar("2026-11-06", 101), listingBar("2026-11-09", 90)}
	for _, tc := range []struct {
		name              string
		exchange, primary string
		now               time.Time
		wantLast          string
	}{
		{"Saturday morning in Berlin, Tokyo by exchange", "TSEJ", "", time.Date(2026, 11, 7, 8, 19, 0, 0, berlin), "2026-11-06"},
		{"Saturday morning in Berlin, Tokyo by primary", "SMART", "TSEJ", time.Date(2026, 11, 7, 8, 19, 0, 0, berlin), "2026-11-06"},
		{"Sunday evening in Tokyo", "TSEJ", "", time.Date(2026, 11, 8, 14, 0, 0, 0, berlin), "2026-11-06"},
		{"Monday open in Tokyo", "TSEJ", "", time.Date(2026, 11, 9, 1, 0, 0, 0, berlin), "2026-11-09"},
		{"a venue with no calendar, Saturday", "SMART", "", time.Date(2026, 11, 7, 8, 19, 0, 0, berlin), "2026-11-06"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Settled(bars, tc.exchange, tc.primary, tc.now)
			if len(got) == 0 || date(got[len(got)-1]) != tc.wantLast {
				t.Fatalf("last bar = %v, want %s", got, tc.wantLast)
			}
		})
	}
	if got := Settled(nil, "SEHK", "", time.Now()); got != nil {
		t.Fatalf("no bars read = %v", got)
	}
}

// With the label gone the row reports Friday's close and builds its averages
// without it; a Hong Kong series ending on its last session is untouched.
func TestTechnicalRowReportsTheLastSettledClose(t *testing.T) {
	now := time.Date(2026, 11, 7, 7, 19, 0, 0, time.UTC)
	var bars []ibkrlib.HistoricalBar
	for day := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC); day.Before(time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC)); day = day.AddDate(0, 0, 1) {
		if wd := day.Weekday(); wd != time.Saturday && wd != time.Sunday {
			bars = append(bars, listingBar(day.Format(time.DateOnly), 100))
		}
	}
	withLabel := append(append([]ibkrlib.HistoricalBar{}, bars...), listingBar("2026-11-09", 80))

	row := TechnicalRow("SYNJ", Settled(withLabel, "TSEJ", "", now), nil, nil, now)
	if row.PriceAsOf != "2026-11-06" || row.Price == nil || *row.Price != 100 || row.Bars != len(bars) {
		t.Fatalf("Tokyo row: as of %s price %v bars %d", row.PriceAsOf, row.Price, row.Bars)
	}
	if row.SMA50 == nil || *row.SMA50 != 100 {
		t.Fatalf("Tokyo 50-day average = %v, want the label left out", row.SMA50)
	}
	hk := TechnicalRow("700", Settled(bars, "SEHK", "", now), nil, nil, now)
	if hk.PriceAsOf != "2026-11-06" || hk.Bars != len(bars) {
		t.Fatalf("Hong Kong row: as of %s bars %d", hk.PriceAsOf, hk.Bars)
	}
}
