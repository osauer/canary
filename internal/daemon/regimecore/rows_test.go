// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/rpc"
)

// closedMarketSnapshot is a Saturday read: VIX/VIX3M ranks from Friday's
// closes and USD/JPY from the frozen IDEALPRO quote, both status stale by data
// type, with the cadence class each row's own schedule gives it.
func closedMarketSnapshot(class string) *rpc.RegimeSnapshotResult {
	r := coSignRedSnapshot()
	r.VIXTermStructure = rpc.RegimeVIXTerm{Status: rpc.RegimeStatusStale, DataType: rpc.MarketDataFrozen, Ratio: new(1.16), VIX: new(35.89), VIX3M: new(30.94)}
	r.USDJPY = rpc.RegimeUSDJPY{Status: rpc.RegimeStatusStale, DataType: rpc.MarketDataFrozen, Last: new(158.55), WeeklyChange: new(-0.78)}
	annotateCurrentRows(r)
	r.VIXTermStructure.Freshness = &rpc.RegimeFreshness{Class: class}
	r.USDJPY.Freshness = &rpc.RegimeFreshness{Class: class}
	return r
}

// A frozen reading that is the newest its schedule allows (not_due) is a
// current rating: the summary does not call it stale and no stale warning is
// raised for it. Inside its own window (overdue) the same frozen reading is a
// failed refresh and stays named as stale.
func TestClosedMarketFrozenRowsAreNotStale(t *testing.T) {
	r := closedMarketSnapshot(rpc.RegimeFreshnessNotDue)
	summary := BuildSummary(r)
	if strings.Contains(summary.PunchLine, "stale") {
		t.Fatalf("punch line %q calls not-due closes stale", summary.PunchLine)
	}
	for _, w := range BuildWarnings(r) {
		if w.Code == "vix_term_structure_stale" || w.Code == "usd_jpy_stale" {
			t.Fatalf("warning %q raised for a not-due close", w.Code)
		}
	}

	r = closedMarketSnapshot(rpc.RegimeFreshnessOverdue)
	summary = BuildSummary(r)
	if !strings.Contains(summary.PunchLine, "volatility term structure and FX carry proxy are ranked from stale data") {
		t.Fatalf("punch line %q hides an overdue frozen reading", summary.PunchLine)
	}
	codes := map[string]bool{}
	for _, w := range BuildWarnings(r) {
		codes[w.Code] = true
	}
	if !codes["vix_term_structure_stale"] || !codes["usd_jpy_stale"] {
		t.Fatalf("warnings %v; want both overdue rows warned as stale", codes)
	}
}

type fundingRoundTripFunc func(*http.Request) (*http.Response, error)

func (f fundingRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestRegimeFundingTreasuryLatencyBudget(t *testing.T) {
	// A real Treasury response needed 18.52s. Inspect effective deadlines in
	// the transport instead of making a hermetic test wait for that latency.
	// This catches either the old HTTP timeout or the old enclosing budget.
	day := time.Now().UTC().Truncate(24 * time.Hour)
	requests := make(chan time.Duration, 2)
	orig := setTreasuryHTTPClientForTest(nil)
	client := *orig
	client.Transport = fundingRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		deadline, ok := req.Context().Deadline()
		if !ok || time.Until(deadline) < 20*time.Second {
			return nil, errors.New("Treasury request budget cannot accommodate a 20-second response")
		}
		requests <- time.Until(deadline)
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(treasuryFeedXML([]time.Time{day}))),
			Header:     make(http.Header),
		}, nil
	})
	setTreasuryHTTPClientForTest(&client)
	t.Cleanup(func() { setTreasuryHTTPClientForTest(orig) })

	deps := &Reader{now: time.Now, officialSeries: func(ctx context.Context, seriesID string) ([]SeriesPoint, error) {
		if seriesID == FREDSeriesTBill3M {
			return fetchOfficialRegimeSeries(ctx, seriesID)
		}
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 12*time.Second {
			return nil, errors.New("commercial-paper fetch lost its existing deadline")
		}
		return []SeriesPoint{{Date: day, Value: 4.3}}, nil
	}}
	out := readFundingStress(context.Background(), deps)
	if out.Status != "ok" || out.SpreadBps == nil {
		t.Fatalf("funding should accept the bounded Treasury response: %s %s", out.Status, out.ErrorMessage)
	}
	if len(requests) != 2 {
		t.Fatalf("Treasury month requests = %d, want 2", len(requests))
	}
	for range 2 {
		if budget := <-requests; budget > 25*time.Second {
			t.Fatalf("Treasury HTTP deadline exceeds its 25-second bound: %s", budget)
		}
	}
}

func TestRegimeFundingParentDeadlineRemainsBinding(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	parentDeadline, _ := ctx.Deadline()
	started := make(chan string, 2)
	stopped := make(chan struct{}, 2)
	deps := &Reader{now: time.Now, officialSeries: func(ctx context.Context, seriesID string) ([]SeriesPoint, error) {
		deadline, ok := ctx.Deadline()
		if !ok || !deadline.Equal(parentDeadline) {
			t.Errorf("%s did not inherit the shorter parent deadline", seriesID)
		}
		started <- seriesID
		<-ctx.Done()
		stopped <- struct{}{}
		return nil, ctx.Err()
	}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		out := readFundingStress(ctx, deps)
		if out.Status != "error" || out.SpreadBps != nil {
			t.Errorf("cancelled funding fetch returned a measurement: %s", out.Status)
		}
	}()
	for range 2 {
		<-started
	}
	cancel()
	<-done
	for range 2 {
		<-stopped
	}
}

func treasuryFeedXML(dates []time.Time) string {
	var b strings.Builder
	b.WriteString("<feed>")
	for i, d := range dates {
		fmt.Fprintf(&b,
			"<entry><content><properties><INDEX_DATE>%s</INDEX_DATE><ROUND_B1_CLOSE_13WK_2>%.2f</ROUND_B1_CLOSE_13WK_2></properties></content></entry>",
			d.Format("2006-01-02T15:04:05"), 4.20+float64(i)*0.01)
	}
	b.WriteString("</feed>")
	return b.String()
}

func TestTreasuryBillMonthsAcrossShorterMonths(t *testing.T) {
	for _, tc := range []struct {
		date string
		want [2]string
	}{
		{"2026-03-31", [2]string{"202602", "202603"}},
		{"2026-05-31", [2]string{"202604", "202605"}},
		{"2026-08-31", [2]string{"202607", "202608"}},
		{"2026-01-31", [2]string{"202512", "202601"}},
	} {
		t.Run(tc.date, func(t *testing.T) {
			now, err := time.Parse("2006-01-02", tc.date)
			if err != nil {
				t.Fatal(err)
			}
			if got := treasuryBillMonths(now); got != tc.want {
				t.Fatalf("months = %v, want %v", got, tc.want)
			}
		})
	}
}

// The bill leg's two-month merge is all-or-error: a month that fails to fetch
// must fail the whole read, because a shorter merged series would be cached as
// a complete fresh success and pin the derived spread to the older month for
// the cache's full fresh window.
func TestFetchTreasury13WeekBillAllOrError(t *testing.T) {
	now := time.Now().UTC()
	months := treasuryBillMonths(now)
	prevMonth, curMonth := months[0], months[1]
	prevStart, _ := time.Parse("200601", prevMonth)
	curStart, _ := time.Parse("200601", curMonth)
	prevDates := []time.Time{prevStart.AddDate(0, 0, 10), prevStart.AddDate(0, 0, 12)}
	curDates := []time.Time{curStart.AddDate(0, 0, 1), curStart.AddDate(0, 0, 2)}

	var curMonthMode string // "ok" | "http500" | "empty"
	prevMonthMode := "ok"   // "ok" | "empty"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		month := r.URL.Query().Get("month")
		switch {
		case month == prevMonth && prevMonthMode == "empty":
			fmt.Fprint(w, "<feed></feed>")
		case month == prevMonth:
			fmt.Fprint(w, treasuryFeedXML(prevDates))
		case month == curMonth && curMonthMode == "ok":
			fmt.Fprint(w, treasuryFeedXML(curDates))
		case month == curMonth && curMonthMode == "empty":
			fmt.Fprint(w, "<feed></feed>")
		default:
			http.Error(w, "boom", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	orig := setTreasuryBillRatesXMLURLForTest(func(month string) string { return srv.URL + "?month=" + month })
	t.Cleanup(func() { setTreasuryBillRatesXMLURLForTest(orig) })

	curMonthMode = "ok"
	points, err := fetchTreasury13WeekBill(context.Background())
	if err != nil {
		t.Fatalf("both months ok: unexpected error %v", err)
	}
	if len(points) != len(prevDates)+len(curDates) {
		t.Fatalf("both months ok: got %d points, want %d", len(points), len(prevDates)+len(curDates))
	}
	if last := points[len(points)-1].Date; !last.Equal(curDates[len(curDates)-1]) {
		t.Fatalf("both months ok: series ends %s, want %s", last, curDates[len(curDates)-1])
	}

	curMonthMode = "http500"
	points, err = fetchTreasury13WeekBill(context.Background())
	if err == nil {
		t.Fatalf("current month http500: got %d points and nil error, want error", len(points))
	}
	if !strings.Contains(err.Error(), "month "+curMonth) {
		t.Fatalf("current month http500: error %q does not name the failed month", err)
	}

	// A current-month file with no print yet is how Treasury publishes the
	// first days of every month; the series then ends with the previous
	// month's last print rather than failing the read.
	curMonthMode = "empty"
	points, err = fetchTreasury13WeekBill(context.Background())
	if err != nil {
		t.Fatalf("empty current month: unexpected error %v", err)
	}
	if len(points) != len(prevDates) || !points[len(points)-1].Date.Equal(prevDates[len(prevDates)-1]) {
		t.Fatalf("empty current month: got %d points ending %v, want the %d previous-month points", len(points), points[len(points)-1].Date, len(prevDates))
	}

	// The previous month must still fetch and carry prints: an empty previous
	// month is a truncated feed, and an empty current month cannot excuse it.
	prevMonthMode = "empty"
	if _, err = fetchTreasury13WeekBill(context.Background()); err == nil || !strings.Contains(err.Error(), "month "+prevMonth) {
		t.Fatalf("empty previous month: err=%v, want an error naming %s", err, prevMonth)
	}
}

// Treasury once answered 404 for both month files for a day and a half. The
// months fetch concurrently and their errors were joined in the order they
// arrived, so the same failure read two ways; the series cache, which stays
// quiet while a failure's text repeats, warned 304 times. The same failure
// must read the same every time: previous month first.
func TestFetchTreasury13WeekBillSameFailureReadsTheSame(t *testing.T) {
	months := treasuryBillMonths(time.Now().UTC())
	prevMonth, curMonth := months[0], months[1]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("month") == prevMonth {
			time.Sleep(50 * time.Millisecond) // the current month's answer arrives first
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	orig := setTreasuryBillRatesXMLURLForTest(func(month string) string { return srv.URL + "?month=" + month })
	t.Cleanup(func() { setTreasuryBillRatesXMLURLForTest(orig) })

	_, err := fetchTreasury13WeekBill(t.Context())
	if err == nil {
		t.Fatal("both months 404: got nil error")
	}
	prevAt := strings.Index(err.Error(), "month "+prevMonth)
	curAt := strings.Index(err.Error(), "month "+curMonth)
	if prevAt < 0 || curAt < 0 || prevAt > curAt {
		t.Fatalf("the failure does not name the previous month before the current one, whichever answered first:\n%v", err)
	}
}

func TestFundingUsesSamePublicationJoinAtBothEnds(t *testing.T) {
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	cpDate := now.AddDate(0, 0, -2)
	deps := &Reader{now: func() time.Time { return now }, officialSeries: func(_ context.Context, id string) ([]SeriesPoint, error) {
		if id == FREDSeriesCP3M {
			return []SeriesPoint{{Date: cpDate, Value: 4.2}}, nil
		}
		return []SeriesPoint{{Date: cpDate, Value: 4.1}, {Date: cpDate.AddDate(0, 0, 1), Value: 5.0}}, nil
	}}
	got := readFundingStress(t.Context(), deps)
	if got.SpreadBps == nil || math.Abs(*got.SpreadBps-10) > 1e-8 {
		t.Fatalf("future bill print contaminated current spread: %+v", got)
	}
	if got.TBill3MQuality == nil || !got.TBill3MQuality.AsOf.Equal(cpDate) {
		t.Fatal("joined observation timestamp lost")
	}
}

func TestLiveHYGCannotFreshenOldHistory(t *testing.T) {
	now := time.Date(2026, 9, 4, 18, 0, 0, 0, time.UTC)
	var warnings []string
	deps := hygSpotMissDeps(now.AddDate(0, 0, -10), &warnings)
	deps.now = func() time.Time { return now }
	deps.snapshot = func(context.Context, string, time.Duration) quotes.BriefPrice {
		return quotes.BriefPrice{Price: 79, DataType: "live", ObservedAt: now}
	}
	got := readHYGSPY(t.Context(), deps)
	if got.Status != rpc.RegimeStatusStale || !slices.Contains(got.FieldsMissing, "hyg_history_stale") {
		t.Fatalf("stale baseline promoted by live quote: %+v", got)
	}
	if (hygspyStreaks{}).Fresh(&rpc.RegimeSnapshotResult{HYGSPYDivergence: got}, now) {
		t.Fatal("stale baseline can confirm")
	}
	at := hygspyRowAsOf(now, got)
	if !at.Time.Before(now.AddDate(0, 0, -9)) {
		t.Fatal("source summary hid stale baseline")
	}
}

func TestRegimeSeriesSourceFailureCodes(t *testing.T) {
	at := time.Date(2026, 12, 19, 6, 45, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		err       error
		code      string
		retryable bool
	}{
		{"deadline", context.DeadlineExceeded, rpc.SourceFailureTimeout, true},
		{"status", NewPublicSourceStatusError("x", "403 Forbidden"), rpc.SourceFailureProtocolRejected, true},
		{"joined month status", errors.Join(errors.New("month 202611: other"), NewPublicSourceStatusError("x", "502 Bad Gateway")), rpc.SourceFailureProtocolRejected, true},
		{"unparsable answer", errors.New("CSV missing date or BAMLH0A0HYM2 column"), rpc.SourceFailureInvalidPayload, false},
	} {
		f := seriesSourceFailure(tc.err, at)
		if f.Code != tc.code || f.Retryable != tc.retryable || !rpc.ValidSourceFailure(&f) {
			t.Errorf("%s: failure = %+v", tc.name, f)
		}
	}
}

// vvix_daily_v3: amber is a transition (level AND 5-session rise), never a
// resting zone; red at 120 ignores trend; a missing rise holds amber at
// level rather than softening the warning.
func TestClassifyVolOfVolBandV3(t *testing.T) {
	v := func(x float64) *float64 { return &x }
	cases := []struct {
		name   string
		vvix   *float64
		rise5d *float64
		want   string
	}{
		{"below level", v(85), v(20), "green"},
		{"at level, falling", v(92.5), v(-2.9), "green"},
		{"at level, flat", v(95), v(0), "green"},
		{"at level, rising under gate", v(95), v(2.9), "green"},
		{"at level, rising at gate", v(95), v(3.0), "yellow"},
		{"at level, rise unknown", v(95), nil, "yellow"},
		{"under the red line, flat", v(115), v(0), "green"},
		{"under the red line, rising", v(119.9), v(5), "yellow"},
		{"red ignores trend", v(121), v(-10), "red"},
		{"red boundary", v(120), nil, "red"},
		{"no reading", nil, v(5), ""},
	}
	for _, tc := range cases {
		if got := classifyVolOfVolBand(tc.vvix, tc.rise5d); got != tc.want {
			t.Errorf("%s: band = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The funding fetcher must serve the five-publication rise the v2 band keys
// on: CP-dated observations joined to the newest bill print at or before each
// date, within the calibration replay's three-day slack.
func TestFetchRegimeFundingStressComputesChange5(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 8, d, 0, 0, 0, 0, time.UTC) }
	cp := []SeriesPoint{}
	bill := []SeriesPoint{}
	// Business days Jul 28 .. Aug 10 style: 3,4,5,6,7,10 plus three prior.
	for i, d := range []int{1, 4, 5, 6, 7, 8, 10} {
		cp = append(cp, SeriesPoint{Date: day(d), Value: 3.80 + float64(i)*0.01})
		bill = append(bill, SeriesPoint{Date: day(d), Value: 3.70})
	}
	deps := &Reader{now: time.Now, officialSeries: func(_ context.Context, id string) ([]SeriesPoint, error) {
		if id == FREDSeriesCP3M {
			return cp, nil
		}
		return bill, nil
	}}
	out := readFundingStress(context.Background(), deps)
	if out.SpreadBps == nil || out.Change5Bps == nil {
		t.Fatalf("spread=%v change5=%v, want both computed (status %s %s)", out.SpreadBps, out.Change5Bps, out.Status, out.ErrorMessage)
	}
	// Latest Aug 10 spread 16bp minus five publications back (Aug 4) 11bp.
	if got := *out.Change5Bps; got < 4.9 || got > 5.1 {
		t.Fatalf("change5 = %.2f bp, want ~5", got)
	}
}

// funding_cp_tbill_v2 mirrors the same shape: amber needs level AND a +10 bp
// rise over five CP publications, red at 75 bp ignores trend, and a missing
// rise holds amber at level.
func TestClassifyFundingStressBandV2(t *testing.T) {
	v := func(x float64) *float64 { return &x }
	cases := []struct {
		name   string
		spread *float64
		rise   *float64
		want   string
	}{
		{"calm level", v(10), v(50), "green"},
		{"at level, flat", v(31), v(0), "green"},
		{"at level, rising under gate", v(31), v(9), "green"},
		{"at level, rising at gate", v(31), v(10), "yellow"},
		{"at level, rise unknown", v(31), nil, "yellow"},
		{"red ignores trend", v(80), v(-20), "red"},
		{"red boundary", v(75), nil, "red"},
		{"no reading", nil, v(50), ""},
	}
	for _, tc := range cases {
		if got := classifyFundingStressBand(tc.spread, tc.rise); got != tc.want {
			t.Errorf("%s: band = %q, want %q", tc.name, got, tc.want)
		}
	}
}
