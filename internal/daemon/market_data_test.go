// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestMarketHistorySMARTUsesResolvedSession(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, now, wantDay string }{
		{"Sunday", "2026-09-13T12:00:00Z", "2026-09-11"},
		{"holiday_Monday", "2026-09-07T16:00:00Z", "2026-09-04"},
		{"after_holiday_before_premarket", "2026-09-08T07:59:00Z", "2026-09-04"},
		{"after_holiday_premarket", "2026-09-08T08:00:00Z", "2026-09-08"},
		{"spring_DST", "2026-03-08T12:00:00Z", "2026-03-06"},
		{"fall_DST_before_premarket", "2026-11-02T08:59:00Z", "2026-10-30"},
		{"fall_DST_premarket", "2026-11-02T09:00:00Z", "2026-11-02"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now, _ := time.Parse(time.RFC3339, tc.now)
			start, _ := time.ParseInLocation("2006-01-02", tc.wantDay, loc)
			p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "SYNTH", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "1D"}
			got, err := fetchMarketHistory(t.Context(), p, 0, now, func(_ context.Context, c broker.Instrument, days int, interval string, _ time.Duration) (broker.BarSeries, error) {
				if days < int(math.Ceil(now.Sub(start).Hours()/24)) || days > 6 || interval != "5 mins" {
					t.Errorf("acquisition cannot cover the selected session within its bound: days=%d interval=%s start=%s", days, interval, start)
				}
				if c.Venue != "SMART" || c.ID != "" || c.Primary != "" {
					t.Fatal("unresolved request was relabelled before broker resolution")
				}
				c.ID, c.Primary = "123456", "NYSE"
				return broker.BarSeries{Instrument: c, WhatToShow: "TRADES", Bars: []broker.Bar{
					{Time: start.Add(-20 * time.Hour), Close: 99, Volume: 10},
					{Time: start.Add(4 * time.Hour), Close: 101, Volume: 20},
				}}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if !got.RequestedStart.Equal(start) || len(got.Points) != 1 || got.Points[0].Value != 101 || got.Contract.PrimaryExch != "NYSE" {
				t.Fatalf("resolved session not retained exactly: %+v", got)
			}
			if got.Range != "1D" || got.AsOf != now || got.RegularHoursOnly || got.TimestampKind != "instant" || got.PriceBasis != "TRADES" {
				t.Fatalf("selection lost source semantics: %+v", got)
			}
		})
	}
}

func TestMarketHistoryUnsupportedVenueKeepsRollingWindow(t *testing.T) {
	now := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "SYNTH", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "1D"}
	got, err := fetchMarketHistory(t.Context(), p, 0, now, func(_ context.Context, c broker.Instrument, _ int, _ string, _ time.Duration) (broker.BarSeries, error) {
		c.ID, c.Primary = "123456", "LSE"
		return broker.BarSeries{Instrument: c, WhatToShow: "TRADES", Bars: []broker.Bar{
			{Time: now.Add(-48 * time.Hour), Close: 99},
			{Time: now.Add(-time.Hour), Close: 101},
		}}, nil
	})
	if err != nil || !got.RequestedStart.Equal(now.Add(-24*time.Hour)) || len(got.Points) != 1 || got.Points[0].Value != 101 {
		t.Fatalf("unknown venue acquired a US calendar: %+v %v", got, err)
	}
}

// A refused bar must name itself: the refusal is logged on every refresh, and
// "invalid historical observation" alone could not tell a broker no-trade
// placeholder from a corrupt bar (MOTS 1Y).
func TestMarketHistoryRefusalNamesTheObservation(t *testing.T) {
	now := time.Date(2026, 10, 6, 13, 0, 0, 0, time.UTC)
	p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "SYNTH", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "1Y"}
	_, err := fetchMarketHistory(t.Context(), p, 0, now, func(_ context.Context, c broker.Instrument, _ int, _ string, _ time.Duration) (broker.BarSeries, error) {
		c.ID, c.Primary = "123456", "PINK"
		return broker.BarSeries{Instrument: c, WhatToShow: "TRADES", Bars: []broker.Bar{
			{Time: time.Date(2026, 1, 14, 0, 0, 0, 0, time.UTC), Open: 0.0002, High: 0.0002, Low: 0.0002, Close: 0.0002, Volume: 100},
			{Time: time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC), Open: 0, High: 0.0001, Low: 0, Close: 0, Volume: 0},
		}}, nil
	})
	want := "invalid historical observation 2026-01-15: open 0 high 0.0001 low 0 close 0 volume 0"
	if err == nil || err.Error() != want {
		t.Fatalf("refusal = %v, want %q", err, want)
	}
}

// IBKR answers a sparse OTC 1Y read with sessions older than the window. The
// MOTS 1Y read refused a year of valid bars for a 2024-12-05 bar with a zero
// close, a bar the window drops unshown.
func TestMarketHistoryIgnoresPricesBeforeTheWindow(t *testing.T) {
	now := time.Date(2026, 10, 6, 13, 0, 0, 0, time.UTC)
	p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "SYNTH", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "1Y"}
	got, err := fetchMarketHistory(t.Context(), p, 0, now, func(_ context.Context, c broker.Instrument, _ int, _ string, _ time.Duration) (broker.BarSeries, error) {
		c.ID, c.Primary = "123456", "PINK"
		return broker.BarSeries{Instrument: c, WhatToShow: "TRADES", Bars: []broker.Bar{
			{Time: time.Date(2024, 12, 5, 0, 0, 0, 0, time.UTC), Open: 0.0001, High: 0.0001, Low: 0, Close: 0, Volume: 250},
			{Time: time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC), Open: 0.0002, High: 0.0002, Low: 0.0002, Close: 0.0002, Volume: 250},
			{Time: time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC), Open: 0.0002, High: 0.0002, Low: 0.0002, Close: 0.0002},
		}}, nil
	})
	if err != nil || len(got.Points) != 2 || !got.Points[0].At.Equal(time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("pre-window bar decided the window: %+v %v", got, err)
	}
}

func TestMarketHistoryCannotTurnDailyBarsIntoIntraday(t *testing.T) {
	for _, r := range []string{"", "All", "1S", "unbounded"} {
		if _, _, err := marketHistoryWindow(r, time.Now()); err == nil {
			t.Fatal("unbounded history accepted")
		}
	}
	_, interval, err := marketHistoryWindow("1D", time.Now())
	if err != nil || interval != "5 mins" {
		t.Fatal("intraday request became daily data")
	}
}
func TestUnderlyingQuoteRetainsHeldStockIdentity(t *testing.T) {
	g := rpc.PositionGroup{Underlying: "SYNTH", Stock: &rpc.PositionView{ConID: 91, Symbol: "SYNTH", SecType: "STOCK", Currency: "EUR", Exchange: "IBIS"}}
	c, ok := rpc.UnderlyingMarketContract(g)
	if !ok || c.ConID != 91 || c.Currency != "EUR" || c.Exchange != "IBIS" {
		t.Fatal("held identity lost")
	}
	g.Stock = nil
	g.Options = []rpc.PositionView{{Symbol: "SYNTH", Currency: "USD"}}
	c, ok = rpc.UnderlyingMarketContract(g)
	if !ok || c.SecType != "STK" || c.ConID != 0 {
		t.Fatal("option identity masquerades as underlying")
	}
}

func TestHistoryCalendarRangeDoesNotExposeRoundedBrokerLookback(t *testing.T) {
	now := time.Date(2026, 9, 9, 16, 0, 0, 0, time.UTC)
	for r, want := range map[string]string{"1Y": "2025-09-09", "5Y": "2021-09-09", "YTD": "2026-01-01", "1M": "2026-08-09"} {
		if got := marketHistoryStart(r, now).Format("2006-01-02"); got != want {
			t.Fatalf("%s: %s != %s", r, got, want)
		}
	}
}

func TestMarketHistoryClampsMonthEnds(t *testing.T) {
	for _, tc := range []struct{ now, rangeName, want string }{
		{"2026-03-31", "1M", "2026-02-28"},
		{"2024-03-31", "1M", "2024-02-29"},
		{"2026-10-31", "6M", "2026-04-30"},
		{"2024-02-29", "1Y", "2023-02-28"},
		{"2024-02-29", "5Y", "2019-02-28"},
	} {
		now, _ := time.Parse("2006-01-02", tc.now)
		now = now.Add(16*time.Hour + 17*time.Minute)
		got := marketHistoryStart(tc.rangeName, now)
		if got.Format("2006-01-02") != tc.want || got.Hour() != 16 || got.Minute() != 17 {
			t.Fatalf("%s %s: got %s, want %s at 16:17", tc.now, tc.rangeName, got, tc.want)
		}
	}
}

// On a closed venue without an embedded calendar the padded 1D read returns
// only older bars. The day ending at the newest bar is served, as
// selectStoredHistory does for recorded history, instead of an error.
func TestMarketHistoryClosedVenueServesItsLastTradedDay(t *testing.T) {
	sunday := time.Date(2026, 9, 20, 4, 9, 0, 0, time.UTC)
	p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{ConID: 654321, Symbol: "ES", SecType: "FUT", Exchange: "CME", Currency: "USD", Expiry: "20261218"}, Range: "1D"}
	friday := time.Date(2026, 9, 18, 20, 55, 0, 0, time.UTC)
	got, err := fetchMarketHistory(t.Context(), p, 0, sunday, func(_ context.Context, c broker.Instrument, _ int, _ string, _ time.Duration) (broker.BarSeries, error) {
		return broker.BarSeries{Instrument: c, WhatToShow: "TRADES", Bars: []broker.Bar{
			{Time: friday.Add(-30 * time.Hour), Close: 98},
			{Time: friday.Add(-20 * time.Hour), Close: 99},
			{Time: friday, Close: 101},
		}}, nil
	})
	if err != nil || !got.RequestedStart.Equal(friday.Add(-24*time.Hour)) || len(got.Points) != 2 || !got.End.Equal(friday) {
		t.Fatalf("a closed venue's last traded day was not served: %+v %v", got, err)
	}
}

// TestMarketSnapshotCountsDelayedPreviousCloseAsCovered witnesses the
// unentitled index served off-session from IBKR's delayed-frozen feed: it
// carries only a previous close, with no current price and no regular close,
// and made every market snapshot partial although delayed prices are
// accepted with their labels. It is covered and named as delayed; rows with
// nothing to display stay missing.
func TestMarketSnapshotCountsDelayedPreviousCloseAsCovered(t *testing.T) {
	offSession := time.Date(2026, 9, 25, 2, 0, 0, 0, time.UTC)
	quote := func(dataType string) *rpc.Quote {
		q := &rpc.Quote{Symbol: "SYNX", Contract: rpc.ContractParams{Symbol: "SYNX", SecType: "IND", Exchange: "NASDAQ", Currency: "USD"}, PrevClose: new(24000.5), DataType: dataType, AsOf: offSession}
		quotes.Decorate(q, marketcal.Market(""))
		return q
	}
	delayed := quote(rpc.MarketDataDelayedFrozen)
	if delayed.PriceSource != "prev_close" || delayed.DataType != rpc.MarketDataPrevClose || delayed.FeedType != rpc.MarketDataDelayedFrozen || delayed.QuotePrice != nil || delayed.RegularClose != nil || delayed.Price == nil {
		t.Fatalf("fixture is not the delayed-frozen previous-close shape: %+v", delayed)
	}
	if delayed.QuoteQuality != "prev_close" || !slices.ContainsFunc(delayed.WarningDetails, func(w rpc.DataWarning) bool { return w.Code == "delayed_feed" }) {
		t.Fatalf("delayed previous close lost its labels: quality=%q warnings=%+v", delayed.QuoteQuality, delayed.WarningDetails)
	}
	live := &rpc.Quote{Symbol: "SYNL", Contract: rpc.ContractParams{Symbol: "SYNL", SecType: "IND", Currency: "USD"}, Last: new(5000.0), PrevClose: new(4990.0), DataType: rpc.MarketDataFrozen, AsOf: offSession}
	quotes.Decorate(live, marketcal.Market(""))
	snapshot := func(extra ...rpc.MarketInstrument) *rpc.MarketSnapshotResult {
		result := &rpc.MarketSnapshotResult{CoverageStatus: "complete", Instruments: []rpc.MarketInstrument{
			{Key: "nasdaq", Name: "Synthetic delayed index", Kind: "index", Quote: delayed},
			{Key: "sp500", Name: "Synthetic live index", Kind: "index", Quote: live},
		}}
		result.Underlyings = extra
		markMarketSnapshotCoverage(result)
		return result
	}
	if got := snapshot(); got.CoverageStatus != "complete" || !slices.Equal(got.Delayed, []string{"Synthetic delayed index"}) {
		t.Fatalf("delayed previous close counted as missing: coverage=%s delayed=%v", got.CoverageStatus, got.Delayed)
	}
	stale := *quote(rpc.MarketDataDelayedFrozen)
	stale.Stale = true
	for name, row := range map[string]rpc.MarketInstrument{
		"error":                   {Name: "SYNE", Error: "no ticks"},
		"no quote":                {Name: "SYNN"},
		"live previous close":     {Name: "SYNP", Quote: quote(rpc.MarketDataLive)},
		"stale delayed":           {Name: "SYNS", Quote: &stale},
		"delayed without a close": {Name: "SYND", Quote: &rpc.Quote{Symbol: "SYND", DataType: rpc.MarketDataDelayedFrozen}},
	} {
		if got := snapshot(row); got.CoverageStatus != "partial" {
			t.Fatalf("%s row counted as covered", name)
		}
	}
}

// TestMarketSnapshotFollowsHistoryOnlyForPricedRows witnesses the delisted
// holding whose code-200 stale shell still carries the position ConID: the
// snapshot followed its 1D and 1Y history, so the background refresh asked
// IBKR for a definition every broker session. Only a row the broker priced
// is followed.
func TestMarketSnapshotFollowsHistoryOnlyForPricedRows(t *testing.T) {
	contract := func(conID int, symbol string) rpc.ContractParams {
		return rpc.ContractParams{ConID: conID, Symbol: symbol, SecType: "STK", Exchange: "SMART", Currency: "USD"}
	}
	priced := contract(900101, "SYNP")
	dead := contract(900102, "SYNTHQ")
	result := &rpc.MarketSnapshotResult{Underlyings: []rpc.MarketInstrument{
		{Key: "SYNP", Name: "SYNP", Kind: "underlying", Quote: &rpc.Quote{Symbol: "SYNP", Contract: priced, QuotePrice: new(12.5)}},
		{Key: "SYNTHQ", Name: "SYNTHQ", Kind: "underlying", Quote: &rpc.Quote{Symbol: "SYNTHQ", Contract: dead, Stale: true, StaleReason: `subscription "SYNTHQ" rejected by gateway: code=200 msg=No security definition has been found for the request`}},
	}}
	followed := map[string]bool{}
	s := &Server{testSeams: serverTestSeams{marketHistoryFetchForTest: func(_ context.Context, p rpc.MarketHistoryParams, _ int, _ time.Time) (*rpc.MarketHistoryResult, error) {
		if p.Contract.ConID != priced.ConID && p.Contract.ConID != dead.ConID {
			t.Errorf("followed %+v", p.Contract)
		}
		followed[p.Contract.Symbol+" "+p.Range] = true
		return nil, errors.New("synthetic")
	}}}
	s.followSnapshotHistory(result)
	s.charts().refreshMarketHistoryDue(t.Context())
	for _, r := range []string{"1D", "1Y"} {
		if !followed["SYNP "+r] {
			t.Fatalf("priced row lost its %s history interest", r)
		}
		if followed["SYNTHQ "+r] {
			t.Fatalf("code-200 shell registered %s history interest", r)
		}
	}
	if len(followed) != 2 {
		t.Fatalf("interest = %v, want the priced row's 1D and 1Y", followed)
	}
}

// The broker answers a 1D read with several days of five-minute bars so the
// session can be found. The days before it are retained with it, so an
// intraday baseline rests on the sessions the broker already sent rather
// than on the days a series happened to survive in the chart cache. The
// served selection is still the one session.
func TestMarketHistoryIntradayKeepsThePriorDaysTheBrokerSent(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	now := time.Date(2026, 9, 23, 11, 0, 0, 0, ny)
	p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "SYNTH", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "1D"}
	got, err := fetchRetainedMarketHistory(t.Context(), routeForTest, p, 0, now, func(_ context.Context, c broker.Instrument, _ int, _ string, _ time.Duration) (broker.BarSeries, error) {
		c.ID, c.Primary = "123456", "NYSE"
		var bars []broker.Bar
		for _, day := range []int{18, 21, 22, 23} {
			bars = append(bars, broker.Bar{Time: time.Date(2026, 9, day, 9, 30, 0, 0, ny), Open: 100, High: 101, Low: 99, Close: 100, Volume: 1000})
		}
		bars = append(bars, broker.Bar{Time: time.Date(2026, 9, 21, 9, 35, 0, 0, ny), Close: -1}) // a bad print before the session is dropped, not fatal
		slices.SortFunc(bars, func(a, b broker.Bar) int { return a.Time.Compare(b.Time) })
		return broker.BarSeries{Instrument: c, WhatToShow: "TRADES", Bars: bars}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Points) != 4 || !got.Start.Equal(got.Points[0].At) {
		t.Fatalf("prior days not retained: %d points %+v", len(got.Points), got.Points)
	}
	session := time.Date(2026, 9, 23, 0, 0, 0, 0, ny)
	if !got.RequestedStart.Equal(session) {
		t.Errorf("requested start %s, want the session %s", got.RequestedStart, session)
	}
	served := selectStoredHistory(&storedMarketHistory{Result: *got}, now, p, now, "ibkr", "", false)
	if len(served.Points) != 1 || served.Points[0].At.Day() != 23 {
		t.Errorf("served selection is not the one session: %+v", served.Points)
	}
}
