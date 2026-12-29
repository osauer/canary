// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"encoding/binary"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
)

// wireBar is one bar as a client reads it off the wire.
type wireBar struct {
	at                     time.Time
	open, high, low, close float64
}

// askIntraday sends the request the daemon's charts send (formatDate 2, all
// hours) and reads the bars of its answer.
func askIntraday(t *testing.T, cl *client, reqID int, contract []string, end, size, duration string) []wireBar {
	t.Helper()
	id := strconv.Itoa(reqID)
	req := append([]string{id}, contract...)
	cl.send(textMessage(reqHistoricalData, append(req, "0", end, size, duration, "0", "TRADES", "2", "0", "")...))
	var bars []wireBar
	for {
		body := cl.read()
		wire := int(binary.BigEndian.Uint32(body[:4]))
		f := strings.Split(string(body[4:]), "\x00")
		switch {
		case wire == msgHistoricalData && f[0] == id:
			for i := range atoi(f[1]) {
				b := f[2+8*i:]
				secs, err := strconv.ParseInt(b[0], 10, 64)
				if err != nil || secs < 1e9 {
					t.Fatalf("an intraday bar is dated %q, want seconds since 1970", b[0])
				}
				v := make([]float64, 4)
				for k := range v {
					v[k], _ = strconv.ParseFloat(b[1+k], 64)
				}
				bars = append(bars, wireBar{time.Unix(secs, 0).UTC(), v[0], v[1], v[2], v[3]})
			}
		case wire == msgHistoricalDataEnd && f[0] == id:
			return bars
		case wire == protoOffset+msgError && (strings.Contains(string(body), "Historical Market Data") || strings.Contains(string(body), "not simulated")):
			t.Fatalf("refused: %q", body[4:])
		}
	}
}

func stockFields(conID, symbol, exchange, currency string) []string {
	return []string{conID, symbol, "STK", "", "", "", "", exchange, "", currency, "", ""}
}

// startAt is a simulator whose broker's clock reads *now.
func startAt(t *testing.T, book *Book, now *time.Time) *client {
	t.Helper()
	s := Start(t, Options{Book: book, Now: func() time.Time { return *now }})
	cl := dialClient(t, s, 7)
	cl.until(msgManagedAccounts)
	return cl
}

// A chart's request gets bars of the size it names, each dated by its start on
// that size's grid, inside the venue's hours, up to the one under way, which
// closes on the price the quote serves.
func TestIntradayHistoryFollowsTheSession(t *testing.T) {
	syna, syne, synh := stockFields("900001", "SYNA", "SMART", "USD"), stockFields("900401", "SYNE", "SMART", "EUR"), stockFields("900701", "SYNH", "SEHK", "HKD")
	for _, tc := range []struct {
		name, now, end, size, duration string
		contract                       []string
		first, last                    string
		count                          int
		price                          float64 // the last bar's close; 0 for a bar in the past
	}{
		{"New York, in the session", "2026-07-14T15:07:20Z", "", "5 mins", "1 D", syna, "2026-07-14T13:30:00Z", "2026-07-14T15:05:00Z", 20, 50},
		{"on a bar's edge the next one has not begun", "2026-07-14T15:05:00Z", "", "5 mins", "1 D", syna, "2026-07-14T13:30:00Z", "2026-07-14T15:00:00Z", 19, 50},
		{"half hours over a weekend", "2026-07-13T14:10:00Z", "", "30 mins", "2 D", syna, "2026-07-10T13:30:00Z", "2026-07-13T14:00:00Z", 15, 50},
		{"before the open the last session is Friday's", "2026-07-13T12:00:00Z", "", "5 mins", "1 D", syna, "2026-07-10T13:30:00Z", "2026-07-10T19:55:00Z", 78, 50},
		{"an early close", "2026-11-27T22:00:00Z", "", "30 mins", "1 D", syna, "2026-11-27T14:30:00Z", "2026-11-27T17:30:00Z", 7, 50},
		{"an end in the past", "2026-07-14T15:07:20Z", "20260713-14:00:00", "5 mins", "1 D", syna, "2026-07-13T13:30:00Z", "2026-07-13T13:55:00Z", 6, 0},
		{"Xetra", "2026-07-14T08:01:00Z", "", "30 mins", "1 D", syne, "2026-07-14T07:00:00Z", "2026-07-14T08:00:00Z", 3, 40},
		{"Hong Kong, past the midday break", "2026-07-14T05:10:00Z", "", "30 mins", "1 D", synh, "2026-07-14T01:30:00Z", "2026-07-14T05:00:00Z", 6, 82.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := mustTime(t, tc.now)
			bars := askIntraday(t, startAt(t, EuropeanBook(), &now), 1, tc.contract, tc.end, tc.size, tc.duration)
			if len(bars) != tc.count || !bars[0].at.Equal(mustTime(t, tc.first)) || !bars[len(bars)-1].at.Equal(mustTime(t, tc.last)) {
				t.Fatalf("%d bars %+v, want %d from %s to %s", len(bars), bars, tc.count, tc.first, tc.last)
			}
			for i, b := range bars {
				if b.at.Unix()%int64(intradaySizes[tc.size]/time.Second) != 0 || i > 0 && !b.at.After(bars[i-1].at) {
					t.Errorf("bar %d at %s is off the grid or out of order", i, b.at)
				}
				if b.low > min(b.open, b.close) || b.high < max(b.open, b.close) || b.low <= 0 {
					t.Errorf("bar %d is no range: %+v", i, b)
				}
			}
			if got := bars[len(bars)-1].close; tc.price != 0 && got != tc.price {
				t.Errorf("the last bar closes at %v, the quote is %v", got, tc.price)
			}
		})
	}
}

// Requests repeat each other: the same moment gets the same answer, and five
// minutes later every completed bar stands and one bar is added.
func TestIntradayHistoryRepeatsItsCompletedBars(t *testing.T) {
	now := mustTime(t, "2026-07-14T15:07:20Z")
	cl := startAt(t, nil, &now)
	syna := stockFields("900001", "SYNA", "SMART", "USD")
	first := askIntraday(t, cl, 1, syna, "", "5 mins", "6 D")
	if len(first) != 5*78+20 {
		t.Fatalf("six sessions hold %d bars", len(first))
	}
	now = now.Add(time.Minute)
	if again := askIntraday(t, cl, 2, syna, "", "5 mins", "6 D"); !slices.Equal(again, first) {
		t.Fatal("the same bars read a minute later differ")
	}
	now = now.Add(4 * time.Minute)
	later := askIntraday(t, cl, 3, syna, "", "5 mins", "6 D")
	done := len(first) - 1 // the bar under way at the first read may still move
	if len(later) != len(first)+1 || !slices.Equal(later[:done], first[:done]) {
		t.Fatalf("five minutes later %d bars, want the %d completed ones unchanged and one more than %d", len(later), done, len(first))
	}
	if later[len(later)-1].close != 50 || math.Abs(later[done].close-50) > 0.21 {
		t.Fatalf("the newest bars close at %v and %v", later[done].close, later[len(later)-1].close)
	}
}

// A simulated session's hours bound the bars of its day; the days before keep
// their official hours, also when the market is simulated closed.
func TestIntradayHistoryFollowsASimulatedSession(t *testing.T) {
	t.Cleanup(marketcal.ClearSimulatedSessions)
	now := mustTime(t, "2026-07-14T04:32:00Z") // 00:32 in New York
	cl := startAt(t, nil, &now)
	syna := stockFields("900001", "SYNA", "SMART", "USD")
	marketcal.SimulateSession(marketcal.MarketUSEquity, marketcal.Window{Open: now.Add(-30 * time.Minute), Close: now.Add(6 * time.Hour)})
	bars := askIntraday(t, cl, 1, syna, "", "5 mins", "2 D")
	if len(bars) != 78+7 || !bars[77].at.Equal(mustTime(t, "2026-07-13T19:55:00Z")) || !bars[78].at.Equal(mustTime(t, "2026-07-14T04:00:00Z")) {
		t.Fatalf("an open simulated session: %d bars ending %+v", len(bars), bars[max(0, len(bars)-9):])
	}
	marketcal.SimulateSessions(marketcal.MarketUSEquity,
		marketcal.Window{Open: now.Add(-30 * time.Minute), Close: now.Add(-20 * time.Minute)},
		marketcal.Window{Open: now.Add(-10 * time.Minute), Close: now.Add(time.Hour)})
	if bars = askIntraday(t, cl, 2, syna, "", "5 mins", "3 D"); len(bars) != 78+3+3 {
		t.Fatalf("two simulated sessions after an official one: %d bars", len(bars))
	}
	marketcal.SimulateSession(marketcal.MarketUSEquity, marketcal.Window{})
	if bars = askIntraday(t, cl, 3, syna, "", "5 mins", "1 D"); len(bars) != 78 || !bars[77].at.Equal(mustTime(t, "2026-07-13T19:55:00Z")) {
		t.Fatalf("a market simulated closed: %d bars", len(bars))
	}
}

// A market without a calendar trades round the clock on weekdays.
func TestIntradayHistoryOfACurrencyPair(t *testing.T) {
	now := mustTime(t, "2026-07-13T00:12:00Z") // a Monday
	cl := startAt(t, nil, &now)
	bars := askIntraday(t, cl, 1, []string{"15016059", "USD", "CASH", "", "", "", "", "IDEALPRO", "", "JPY", "", ""}, "", "5 mins", "2 D")
	if len(bars) != 288+3 || !bars[0].at.Equal(mustTime(t, "2026-07-10T00:00:00Z")) || !bars[288].at.Equal(mustTime(t, "2026-07-13T00:00:00Z")) {
		t.Fatalf("%d bars, want all of Friday and three of Monday", len(bars))
	}
}

// A date form the API sources do not settle is refused by name, never
// answered with bars dated by guess.
func TestIntradayHistoryRefusesTheOtherDateForm(t *testing.T) {
	now := mustTime(t, "2026-07-14T15:07:20Z")
	s := Start(t, Options{Now: func() time.Time { return now }})
	cl := dialClient(t, s, 7)
	cl.send(textMessage(reqHistoricalData, append(append([]string{"1"}, stockFields("900001", "SYNA", "SMART", "USD")...), "0", "", "5 mins", "1 D", "0", "TRADES", "1", "0", "")...))
	for {
		if _, body := cl.until(protoOffset + msgError); strings.Contains(string(body), "not simulated") {
			break
		}
	}
	if got := s.Recorder().Unsimulated(); len(got) != 1 {
		t.Fatalf("unsimulated %v", got)
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return at
}
