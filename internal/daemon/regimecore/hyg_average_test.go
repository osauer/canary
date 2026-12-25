// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/regimerows"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// A HYG price at the bottom of its trailing year is said in the credit row,
// and the row's band is the one the 50-day rule gives either way. Synthetic
// closes only.
func TestHYGAtItsYearLowIsSaidWithoutChangingTheBand(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 11, 3, 0, 0, 0, ny) // off-RTH: the latest daily close bands
	read := func(last float64) rpc.RegimeHYGSPYDivergence {
		bars := make([]ibkrlib.HistoricalBar, 0, 360)
		for i := range 360 {
			d := now.AddDate(0, 0, i-360)
			bars = append(bars, ibkrlib.HistoricalBar{Date: d.Format("2006-01-02"), Time: d, Close: 80 - float64(i)/100, High: 81})
		}
		bars[len(bars)-1].Close = last
		var warns []string
		deps := hygSpotMissDeps(now, &warns)
		deps.history = func(context.Context, string, int) ([]ibkrlib.HistoricalBar, error) { return bars, nil }
		return readHYGSPY(context.Background(), deps)
	}
	low := read(75)
	if low.HYGRange52W == nil || low.HYGRange52W.Pos != 0 || !low.HYGAt52WLow {
		t.Fatalf("HYG at the year's lowest close: range %+v, at low %v", low.HYGRange52W, low.HYGAt52WLow)
	}
	if row := regimerows.HYGSPY(now, low); !strings.Contains(row.Value, "at 52w low") {
		t.Errorf("credit row does not say HYG is at its 52-week low: %q", row.Value)
	}
	above := read(79)
	if above.HYGAt52WLow || above.HYGRange52W == nil || above.HYGRange52W.Pos == 0 {
		t.Fatalf("HYG above its low read as at the low: %+v", above.HYGRange52W)
	}
	if row := regimerows.HYGSPY(now, above); strings.Contains(row.Value, "at 52w low") {
		t.Errorf("credit row claims a 52-week low: %q", row.Value)
	}
	unflagged := low
	unflagged.HYGAt52WLow = false
	if got, want := regimerows.HYGSPY(now, low).Band, regimerows.HYGSPY(now, unflagged).Band; got != want {
		t.Errorf("the 52-week low changed the band: %v, want %v", got, want)
	}
	monitor := func(r rpc.RegimeHYGSPYDivergence) string {
		m := rpc.CompactRegimeMonitor(&rpc.RegimeSnapshotResult{HYGSPYDivergence: r})
		for _, row := range m.Indicators {
			if row.Name == "HYG/SPY" {
				return row.Reading
			}
		}
		t.Fatal("no HYG/SPY monitor row")
		return ""
	}
	if !strings.Contains(monitor(low), "at 52w low") || strings.Contains(monitor(above), "at 52w low") {
		t.Errorf("monitor reading: at low %q, above %q", monitor(low), monitor(above))
	}
}

// The credit row states the 50-day average it is judged against: its
// level, HYG's distance from it and since which close HYG has been on that
// side, counted on the same daily closes the average is taken from.
// Synthetic closes only.
func TestHYGRowStatesItsAverageAndSinceWhen(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 11, 3, 0, 0, 0, ny) // off-RTH: the latest daily close bands
	read := func(bars []ibkrlib.HistoricalBar) rpc.RegimeHYGSPYDivergence {
		var warns []string
		deps := hygSpotMissDeps(now, &warns)
		deps.history = func(context.Context, string, int) ([]ibkrlib.HistoricalBar, error) { return bars, nil }
		return readHYGSPY(context.Background(), deps)
	}
	series := func(n, below int) []ibkrlib.HistoricalBar {
		bars := make([]ibkrlib.HistoricalBar, 0, n)
		for i := range n {
			d := now.AddDate(0, 0, i-n)
			c := 40.0
			if i >= n-below {
				c = 39.0
			}
			bars = append(bars, ibkrlib.HistoricalBar{Date: d.Format("2006-01-02"), Time: d, Close: c, High: 41})
		}
		return bars
	}
	bars := series(200, 12)
	r := read(bars)
	wantAvg := (38*40.0 + 12*39.0) / 50
	if r.HYG50DMA == nil || *r.HYG50DMA != wantAvg {
		t.Fatalf("average %v, want %v", r.HYG50DMA, wantAvg)
	}
	wantPct := (39 - wantAvg) / wantAvg * 100
	if r.HYGVs50DMAPct == nil || *r.HYGVs50DMAPct != wantPct {
		t.Errorf("distance %v, want %v", r.HYGVs50DMAPct, wantPct)
	}
	first, last := bars[len(bars)-12].Date, bars[len(bars)-1].Date
	if run := r.HYG50DMARun; run == nil || run.Side != "below" || run.Since != first || run.Sessions != 12 || run.Through != last {
		t.Fatalf("run %+v, want below since %s for 12 sessions through %s", run, first, last)
	}
	if r.HYGClose == nil || *r.HYGClose != 39 || r.CloseSession != last {
		t.Fatalf("judged close %v of %q, want 39 of %s", r.HYGClose, r.CloseSession, last)
	}
	reading, context := rpc.HYGSPYReading(r), rpc.HYGSPYContext(r)
	for _, want := range []string{
		"HYG close 39.00",
		"below 50-day avg 39.76 since " + readingDayOf(t, first),
	} {
		if !strings.Contains(reading, want) {
			t.Errorf("reading %q lacks %q", reading, want)
		}
	}
	for _, want := range []string{
		"50-day average of the settled closes to " + readingDayOf(t, last) + ", HYG below it at 12 closes running",
		"SPY now 530.00",
		"5.4% below its 52-week high",
	} {
		if !strings.Contains(context, want) {
			t.Errorf("context %q lacks %q", context, want)
		}
	}
	if strings.Contains(reading+context, "held") {
		t.Errorf("a row never held red speaks of a hold: %q / %q", reading, context)
	}

	// The cross is said only when the bars reach back to it.
	if all := read(series(200, 0)); all.HYG50DMARun != nil || strings.Contains(rpc.HYGSPYReading(all), "since") {
		t.Errorf("a run as old as the window has no since date: %+v, %q", all.HYG50DMARun, rpc.HYGSPYReading(all))
	}
}

// The reading shows HYG now beside the settled close it is judged on, and
// the distance and since date are the close's.
func TestHYGReadingSaysNowBesideTheJudgedClose(t *testing.T) {
	r := rpc.RegimeHYGSPYDivergence{
		HYGPrice: new(40.5), HYGDataType: "live", HYGClose: new(39.5), HYG50DMA: new(40.0),
		HYG50DMARun: &rpc.RegimeAverageRun{Side: "below", Since: "2026-03-02", Sessions: 9, Through: "2026-03-12"},
	}
	if got := rpc.HYGSPYReading(r); !strings.HasPrefix(got, "HYG 40.50 · close 39.50, 1.2% below 50-day avg 40.00 since 2 Mar") {
		t.Errorf("reading %q", got)
	}
}

// A partial bar of a session that has not settled is never part of the
// average or the judged close: during the session today's forming bar is
// left out, and after the close a copy fetched before the settle is too.
// Synthetic closes only.
func TestHYGUnsettledBarNeverMovesTheAverage(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	inSession := time.Date(2026, 8, 11, 12, 0, 0, 0, ny) // a Tuesday, mid-session
	bars := make([]ibkrlib.HistoricalBar, 0, 361)
	for i := range 360 {
		d := inSession.AddDate(0, 0, i-360)
		bars = append(bars, ibkrlib.HistoricalBar{Date: d.Format("2006-01-02"), Time: d, Close: 40, High: 41})
	}
	bars = append(bars, ibkrlib.HistoricalBar{Date: "2026-08-11", Time: inSession, Close: 30, High: 41}) // forming
	var warns []string
	deps := hygSpotMissDeps(inSession, &warns)
	deps.history = func(context.Context, string, int) ([]ibkrlib.HistoricalBar, error) { return bars, nil }
	r := readHYGSPY(context.Background(), deps)
	if r.HYG50DMA == nil || *r.HYG50DMA != 40 || r.HYGClose == nil || *r.HYGClose != 40 || r.CloseSession != "2026-08-10" {
		t.Fatalf("average %v, close %v of %q; want 40 and 40 of 2026-08-10", r.HYG50DMA, r.HYGClose, r.CloseSession)
	}
	if band := rpc.HYGSPYCloseBand(r); band != "green" {
		t.Errorf("band %q on a settled close at its average, want green", band)
	}

	evening := time.Date(2026, 8, 11, 20, 0, 0, 0, ny) // the session has settled
	if kept := settledBarsAt(bars, inSession, evening); HistoryBarSessionDate(kept[len(kept)-1]) != "2026-08-10" {
		t.Errorf("a copy fetched mid-session kept its partial bar after the close")
	}
	if kept := settledBarsAt(bars, evening, evening); HistoryBarSessionDate(kept[len(kept)-1]) != "2026-08-11" {
		t.Errorf("a copy fetched after the settle lost the settled bar")
	}

	// A series with no bar for the last completed session is stale, never
	// judged as current on an older close.
	old := bars[:len(bars)-3] // ends 2026-08-08, a Saturday: the last bar is Friday 7 Aug's
	deps.history = func(context.Context, string, int) ([]ibkrlib.HistoricalBar, error) { return old, nil }
	stale := readHYGSPY(context.Background(), deps)
	if stale.Status != rpc.RegimeStatusStale || !slices.Contains(stale.FieldsMissing, "hyg_history_stale") {
		t.Errorf("a series ending before the last session: status %q, missing %v; want stale with hyg_history_stale", stale.Status, stale.FieldsMissing)
	}
}

// The band enters, holds and leaves red on settled closes only: HYG now
// below its average with the close above enters nothing, HYG now above its
// average with the close below releases nothing, and a close at or above the
// average releases the red. The row says it is held only while the exit rule
// holds it, and the fingerprint does not move with the wording. Synthetic
// prices only.
func TestHYGBandEntersAndLeavesOnClosesOnly(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	streaks := NewStreakStore().CloneForRegimeEvaluation()
	evaluate := func(day time.Time, now, close, spyClose float64) *rpc.RegimeSnapshotResult {
		res := &rpc.RegimeSnapshotResult{AsOf: day, HYGSPYDivergence: rpc.RegimeHYGSPYDivergence{
			Status: rpc.RegimeStatusOK, HYGPrice: new(now), HYGDataType: "live", HYG50DMA: new(40.0),
			SPYPrice: new(spyClose), SPY52WHigh: new(100.0),
			HYGClose: new(close), SPYClose: new(spyClose), SPYClose52WHigh: new(100.0), CloseSession: day.AddDate(0, 0, -1).Format("2006-01-02"),
		}}
		AnnotateMetadata(res, ApplyStreaks(res, streaks))
		return res
	}
	day := func(d int) time.Time { return time.Date(2026, 3, d, 12, 0, 0, 0, ny) }

	if r := evaluate(day(2), 39.0, 40.5, 99).HYGSPYDivergence; r.Band != "green" {
		t.Fatalf("HYG now below its average, close above: band %q, want green", r.Band)
	}
	evaluate(day(3), 39.5, 39.5, 99) // the close below, SPY within 3% of its high
	evaluate(day(4), 39.5, 39.5, 99) // second session: eligible, latched
	red := evaluate(day(5), 39.5, 39.5, 98)
	if red.HYGSPYDivergence.Band != "red" || red.HYGSPYDivergence.RedHeld ||
		red.HYGSPYDivergence.Eligibility == nil || !red.HYGSPYDivergence.Eligibility.Latched {
		t.Fatalf("a red on its own terms: band %q, held %v, eligibility %+v", red.HYGSPYDivergence.Band, red.HYGSPYDivergence.RedHeld, red.HYGSPYDivergence.Eligibility)
	}
	if got := rpc.HYGSPYReading(red.HYGSPYDivergence) + red.HYGSPYDivergence.BandReason; strings.Contains(got, "held") {
		t.Errorf("a latched red the red condition still holds speaks of a hold: %q", got)
	}

	held := evaluate(day(6), 40.5, 39.5, 90) // SPY 10% off its high; HYG now above its average, its close below
	h := held.HYGSPYDivergence
	if h.Band != "red" || !h.RedHeld || h.Streak == nil || h.Streak.Since != "2026-03-03" {
		t.Fatalf("held red: band %q, held %v, streak %+v", h.Band, h.RedHeld, h.Streak)
	}
	got := rpc.HYGSPYReading(h)
	full := h // with every clause the reading can carry
	full.HYGRange52W = &rpc.RegimeRange52W{Low: 39.45, High: 43.12, Pos: 1}
	full.HYG50DMARun = &rpc.RegimeAverageRun{Side: "below", Since: "2026-01-27", Sessions: 25, Through: "2026-03-04"}
	if long := rpc.HYGSPYReading(full); len([]rune(long)) > 141 {
		t.Errorf("a held row's reading runs %d characters, over one cell: %q", len([]rune(long)), long)
	}
	if !strings.Contains(got, "red held since 3 Mar until a close ≥ avg") {
		t.Errorf("held reading %q", got)
	}
	if !strings.Contains(h.BandReason, "SPY no longer near highs") || strings.Contains(h.BandReason, "hysteresis") ||
		!strings.Contains(h.BandReason, "red since 3 Mar, when HYG closed below its average with shares within 3% of their high; held until HYG closes at or above its average") {
		t.Errorf("held band reason %q", h.BandReason)
	}
	unworded := *held
	unworded.HYGSPYDivergence.RedHeld = false
	unworded.HYGSPYDivergence.BandReason = ""
	unworded.HYGSPYDivergence.HYGVs50DMAPct = nil
	unworded.HYGSPYDivergence.HYG50DMARun = nil
	if rpc.BuildRegimeFingerprint(held) != rpc.BuildRegimeFingerprint(&unworded) {
		t.Error("the wording fields moved the regime fingerprint")
	}

	released := evaluate(day(9), 39.8, 40, 90) // closed back at its average; HYG now below it
	if r := released.HYGSPYDivergence; r.Band == "red" || r.RedHeld || strings.Contains(rpc.HYGSPYReading(r)+r.BandReason, "held") {
		t.Errorf("released: band %q, held %v, reading %q", r.Band, r.RedHeld, rpc.HYGSPYReading(r))
	}
}

func readingDayOf(t *testing.T, date string) string {
	t.Helper()
	d, err := time.Parse("2006-01-02", date)
	if err != nil {
		t.Fatal(err)
	}
	return d.Format("2 Jan")
}
