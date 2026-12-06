package daemon

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/osauer/canary/v3/internal/rpc"
)

func calendarReadForTest(t *testing.T, s *Server, p rpc.MarketCalendarParams) (*rpc.MarketCalendarResult, *rpc.MarketCalendarResult) {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := s.handleMarketCalendar(&rpc.Request{Params: raw})
	if err != nil {
		t.Fatal(err)
	}
	read, err := s.handleMarketCalendarRead(context.Background(), &rpc.Request{Params: raw})
	if err != nil {
		t.Fatal(err)
	}
	return plain, read
}

// The calendar read adds the US stock trade day and takes nothing away: the
// fields clients schedule from (state, is_open, open, close, windows, next
// open) are what the plain calendar serves, on every row, at night too.
func TestCalendarReadAddsTradeDayWithoutMovingTheRegularSession(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	for _, at := range []time.Time{
		time.Date(2026, 12, 6, 21, 30, 0, 0, ny), // first night, a Sunday
		time.Date(2026, 12, 7, 10, 0, 0, 0, ny),  // regular
		time.Date(2026, 12, 7, 22, 0, 0, 0, ny),  // Monday night
		time.Date(2026, 12, 24, 18, 0, 0, 0, ny), // early close evening
		time.Date(2026, 11, 18, 22, 0, 0, 0, ny), // before the night session
	} {
		plain, read := calendarReadForTest(t, s, rpc.MarketCalendarParams{Market: "us", At: at, Days: 30})
		strip := func(m rpc.MarketSession) rpc.MarketSession {
			m.Extended, m.Phase, m.TradeDate = nil, "", ""
			return m
		}
		if !reflect.DeepEqual(strip(read.Session), plain.Session) {
			t.Fatalf("%s: the read's session moved a regular-session field:\n got %+v\nwant %+v", at, strip(read.Session), plain.Session)
		}
		if plain.Session.Extended != nil || plain.Session.Phase != "" || plain.Session.TradeDate != "" {
			t.Fatalf("%s: the plain calendar, which the brief and data health embed, carries trade-day fields", at)
		}
		for i := range read.Sessions {
			if !reflect.DeepEqual(strip(read.Sessions[i]), plain.Sessions[i]) {
				t.Fatalf("%s row %s: a regular-session field moved", at, read.Sessions[i].Date)
			}
			regular := read.Sessions[i].State == "regular" || read.Sessions[i].State == "early_close"
			if regular != (read.Sessions[i].Extended != nil) {
				t.Fatalf("%s row %s: state %s, extended %v", at, read.Sessions[i].Date, read.Sessions[i].State, read.Sessions[i].Extended)
			}
		}
	}
}

func TestCalendarReadPhaseAndTradeDate(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	// Sunday night: the calendar row is the weekend's, stocks are trading,
	// and the trade is Monday's.
	_, read := calendarReadForTest(t, s, rpc.MarketCalendarParams{Market: "us", At: time.Date(2026, 12, 6, 21, 30, 0, 0, ny), Days: 2})
	if read.Session.State != "closed" || read.Session.IsOpen || read.Session.Phase != "overnight" || read.Session.TradeDate != "2026-12-07" {
		t.Fatalf("Sunday night: %+v", read.Session)
	}
	monday := read.Sessions[1]
	if monday.Extended == nil || monday.Extended.Overnight == nil ||
		!monday.Extended.Overnight.Open.Equal(time.Date(2026, 12, 6, 21, 0, 0, 0, ny)) ||
		!monday.Extended.Overnight.Close.Equal(time.Date(2026, 12, 7, 4, 0, 0, 0, ny)) ||
		!monday.Extended.PostMarket.Close.Equal(time.Date(2026, 12, 7, 20, 0, 0, 0, ny)) {
		t.Fatalf("Monday's extended windows: %+v", monday.Extended)
	}
	if monday.Phase != "" || monday.TradeDate != "" {
		t.Fatalf("a future row describes a schedule, not an instant: %+v", monday)
	}
	// A date query describes the date, not an instant.
	_, read = calendarReadForTest(t, s, rpc.MarketCalendarParams{Market: "us", Date: "2026-12-08", Days: 1})
	if read.Session.Phase != "" {
		t.Fatalf("date query carries a phase: %q", read.Session.Phase)
	}
	// Other markets are untouched.
	plain, other := calendarReadForTest(t, s, rpc.MarketCalendarParams{Market: "us-options", At: time.Date(2026, 12, 7, 22, 0, 0, 0, ny), Days: 3})
	plain.AsOf, other.AsOf = time.Time{}, time.Time{}
	if !reflect.DeepEqual(plain, other) {
		t.Fatal("the options calendar gained trade-day fields")
	}
	raw, _ := json.Marshal(rpc.MarketCalendarParams{Market: "de", Symbol: "SPY"})
	if _, err := s.handleMarketCalendarRead(context.Background(), &rpc.Request{Params: raw}); err == nil {
		t.Fatal("symbol with a non-US market must be refused")
	}
}

func TestBrokerHoursWindows(t *testing.T) {
	rows := brokerHoursWindows("US/Eastern", "20261207:0400-20261207:2000;20261208:0400-20261208:2000")
	if len(rows) != 2 || rows[0].Open.UTC().Format(time.RFC3339) != "2026-12-07T09:00:00Z" {
		t.Fatalf("rows %+v", rows)
	}
	if brokerHoursWindows("", "20261207:0400-20261207:2000") != nil || brokerHoursWindows("US/Eastern", "garbage") != nil {
		t.Fatal("an unreadable list must give no windows")
	}
	out := (&Server{}).stockBrokerHours(context.Background(), "SPY", time.Unix(1, 0))
	if out.Unavailable == "" || len(out.Trading) != 0 {
		t.Fatalf("without a broker: %+v", out)
	}
}
