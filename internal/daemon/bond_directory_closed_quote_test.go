package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/osauer/canary/v3/internal/rpc"
	ibkrlib "github.com/osauer/canary/v3/pkg/ibkr"
)

// While a bill's session is closed the directory asks the gateway for its
// quote once and serves that price until the open, or for a day. A quote
// read in session, a live one, a failed one, one without a price, one from
// before the last session and a line without hours keep the one-minute and
// thirty-second lives they had.
func TestBondQuoteReadOnceWhileItsSessionIsClosed(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 12, day, hour, minute, 0, 0, berlin) }
	line := synthBondLine(7300, "DE000BU0E352", "EUR", at(14, 0, 0).AddDate(0, 0, 60))
	line.TimeZoneID = "Europe/Berlin"
	line.LiquidHours = "20261214:0800-20261214:1730;20261215:0800-20261215:1730;20261216:0800-20261216:1730"
	if !bondLineClosed(line, at(14, 7, 0)) || bondLineClosed(line, at(14, 9, 0)) || !bondLineClosed(line, at(14, 18, 0)) {
		t.Fatal("the fixture's hours do not read closed before 08:00, open at 09:00 and closed after 17:30")
	}

	stale := func() rpc.BondQuote {
		closePrice := 99.1
		return rpc.BondQuote{Close: &closePrice, StaleReason: "no bid or ask; only the previous close"}
	}
	live := func() rpc.BondQuote {
		bid := 99.2
		return rpc.BondQuote{Bid: &bid, Fresh: true, DataType: "live"}
	}
	now := at(14, 6, 0)
	asked := 0
	var answer func() (rpc.BondQuote, error)
	dir := &bondDirectory{now: func() time.Time { return now }, quote: func(context.Context, ibkrlib.BondContractDetails) (rpc.BondQuote, error) {
		asked++
		return answer()
	}}
	read := func(l ibkrlib.BondContractDetails) rpc.BondQuote {
		t.Helper()
		q, _ := dir.quoteFor(context.Background(), l)
		return q
	}
	step := func(name string, to time.Time, l ibkrlib.BondContractDetails, wantAsked int) rpc.BondQuote {
		t.Helper()
		now = to
		q := read(l)
		if asked != wantAsked {
			t.Fatalf("%s: the gateway was asked %d times, want %d", name, asked, wantAsked)
		}
		return q
	}

	answer = func() (rpc.BondQuote, error) { return stale(), nil }
	step("first read before the open", at(14, 6, 0), line, 1)
	step("two minutes later, still closed", at(14, 6, 2), line, 1)
	if q := step("just before the open", at(14, 7, 59), line, 1); q.Close == nil || *q.Close != 99.1 || q.Fresh {
		t.Fatalf("the reused quote = %+v, want the close read after the close, not fresh", q)
	}
	answer = func() (rpc.BondQuote, error) { return live(), nil }
	if q := step("at the open", at(14, 8, 0), line, 2); !q.Fresh {
		t.Fatalf("at the open the quote = %+v, want a new live read", q)
	}
	step("in session, within a minute", at(14, 8, 0).Add(30*time.Second), line, 2)
	step("in session, a minute on", at(14, 8, 2), line, 3)
	step("in session, last read", at(14, 17, 29), line, 4)
	// The quote read in session is not the closed session's quote.
	answer = func() (rpc.BondQuote, error) { return stale(), nil }
	step("two minutes after the close", at(14, 17, 31), line, 5)
	step("the evening", at(14, 23, 0), line, 5)
	step("a day after that read", at(15, 17, 32), line, 6)

	// A live bid or ask out of session keeps its minute.
	quoted := line
	quoted.ConID = 7302
	answer = func() (rpc.BondQuote, error) { return live(), nil }
	step("live out of session", at(15, 19, 0), quoted, 7)
	step("live out of session, two minutes on", at(15, 19, 2), quoted, 8)

	// A failed read is retried after thirty seconds, closed or not.
	failing := line
	failing.ConID = 7303
	answer = func() (rpc.BondQuote, error) { return rpc.BondQuote{}, errors.New("gateway unavailable") }
	step("a failure", at(15, 19, 4), failing, 9)
	step("a failure, a minute on", at(15, 19, 5), failing, 10)

	// A read that brought no price is asked again after a minute.
	empty := line
	empty.ConID = 7304
	answer = func() (rpc.BondQuote, error) { return rpc.BondQuote{StaleReason: "no price arrived"}, nil }
	step("no price", at(15, 19, 6), empty, 11)
	step("no price, two minutes on", at(15, 19, 8), empty, 12)

	// A close read before one session is not the close after it.
	skipped := line
	skipped.ConID = 7305
	answer = func() (rpc.BondQuote, error) { return stale(), nil }
	step("before Wednesday's open", at(16, 3, 0), skipped, 13)
	step("after Wednesday's close", at(16, 18, 0), skipped, 14)

	// Hours the contract does not carry are not a closed session.
	unknown := line
	unknown.ConID, unknown.LiquidHours, unknown.TradingHours = 7301, "", ""
	answer = func() (rpc.BondQuote, error) { return stale(), nil }
	step("no hours", at(16, 20, 0), unknown, 15)
	step("no hours, two minutes on", at(16, 20, 2), unknown, 16)
}
