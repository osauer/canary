// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quotes

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
)

// lookOf is a line that delivers reads one after another until the reader has
// enough, then ends with err.
func lookOf(err error, reads ...broker.BriefQuote) Look {
	return func(_ context.Context, _ string, _ []string, _ time.Duration, done func(broker.BriefQuote) bool) (broker.BriefQuote, error) {
		var last broker.BriefQuote
		for _, last = range reads {
			if done(last) {
				return last, nil
			}
		}
		return last, err
	}
}

// The price comes from the best tick there is, and a close that stands in for
// a missing print says so whatever the feed was.
func TestBriefPriceTakesTheBestTick(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ticks    Ticks
		price    float64
		dataType string
	}{
		{"last", Ticks{Last: 10, Bid: 8, Ask: 9, Mark: 7, Close: 6, DataType: rpc.MarketDataDelayed}, 10, rpc.MarketDataDelayed},
		{"mid", Ticks{Bid: 8, Ask: 9, Mark: 7, Close: 6}, 8.5, rpc.MarketDataUnknown},
		{"bid", Ticks{Bid: 8, Mark: 7, Close: 6}, 8, rpc.MarketDataUnknown},
		{"ask", Ticks{Ask: 9, Mark: 7, Close: 6}, 9, rpc.MarketDataUnknown},
		{"mark", Ticks{Mark: 7, Close: 6}, 7, rpc.MarketDataUnknown},
		{"close", Ticks{Close: 6, DataType: rpc.MarketDataLive}, 6, rpc.MarketDataPrevClose},
		{"nothing", Ticks{DataType: rpc.MarketDataLive}, 0, ""},
	} {
		if got := BriefPriceOf(tc.ticks); got.Price != tc.price || got.DataType != tc.dataType {
			t.Errorf("%s: %v %q, want %v %q", tc.name, got.Price, got.DataType, tc.price, tc.dataType)
		}
	}
}

// A close alone does not end the wait: a slower print still wins.
func TestBriefLookWaitsPastTheClose(t *testing.T) {
	seen := time.Date(2026, 11, 18, 16, 0, 0, 0, time.UTC)
	got := ReadTicksFrom(t.Context(), lookOf(nil, broker.BriefQuote{Close: 6, FeedType: 1}, broker.BriefQuote{Close: 6, Last: 10, FeedType: 1, ObservedAt: seen}, broker.BriefQuote{Last: 99}), "SYNX", time.Second, nil)
	if got.Last != 10 || got.Close != 6 || !got.observedAt.Equal(seen) {
		t.Fatalf("ticks = %+v, want the read that brought the print", got)
	}
	high := ReadWith52WeekHigh(t.Context(), lookOf(nil, broker.BriefQuote{Last: 10, FeedType: 1}, broker.BriefQuote{Week52High: 12, FeedType: 1}, broker.BriefQuote{Last: 99}), "SYNX", time.Second, nil)
	if high.Price != 10 || high.Week52High != 12 {
		t.Fatalf("price %v high %v, want 10 and 12: the high must be waited for and the price kept", high.Price, high.Week52High)
	}
}

// A broker that does not supply a price is a gap the caller names; only a
// fault is warned about.
func TestBriefLookTellsARefusalFromAFault(t *testing.T) {
	refused := fmt.Errorf("SYNX: %w", broker.ErrNotSupplied)
	for _, tc := range []struct {
		name  string
		err   error
		warns int
	}{{"refusal", refused, 0}, {"no quote right", &broker.NoQuoteRightError{}, 0}, {"fault", errors.New("line lost"), 1}} {
		warned := 0
		got := BriefPriceOf(ReadTicksFrom(t.Context(), lookOf(tc.err), "SYNX", time.Second, func(string, ...any) { warned++ }))
		if warned != tc.warns || (got.Refusal != nil) != (tc.warns == 0) {
			t.Errorf("%s: %d warnings, refusal %v", tc.name, warned, got.Refusal)
		}
	}
}

// A print read before the gateway has said what feed it is on is of unknown
// freshness: it is never called live, since a frozen quote on a closed market
// arrives the same way.
func TestBriefPriceWithoutAFeedNoticeIsNotLive(t *testing.T) {
	got := BriefPriceOf(ReadTicksFrom(t.Context(), lookOf(nil, broker.BriefQuote{Last: 10}), "SYNX", time.Second, nil))
	if got.Price != 10 {
		t.Fatalf("price = %v, want the print 10", got.Price)
	}
	if rpc.IsLiveDataType(got.DataType) {
		t.Errorf("data type %q reads as live for a print with no feed notice", got.DataType)
	}

	high := ReadWith52WeekHigh(t.Context(), lookOf(nil, broker.BriefQuote{Last: 10, Week52High: 12}), "SYNX", time.Second, nil)
	if high.Price != 10 || rpc.IsLiveDataType(high.DataType) {
		t.Errorf("52-week read: price %v, data type %q; want 10 and not live", high.Price, high.DataType)
	}

	// The control: the same print on a feed the gateway called live is live.
	live := BriefPriceOf(ReadTicksFrom(t.Context(), lookOf(nil, broker.BriefQuote{Last: 10, FeedType: 1}), "SYNX", time.Second, nil))
	if live.DataType != rpc.MarketDataLive {
		t.Errorf("data type %q on a live feed, want %q", live.DataType, rpc.MarketDataLive)
	}
}
