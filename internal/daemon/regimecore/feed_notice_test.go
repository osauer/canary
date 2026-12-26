// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// feedNoticeDeps wires the regime fetchers to the production price ladder
// over a look that delivers a current print on the given feed notice; 0 is a
// print the gateway has not yet typed.
func feedNoticeDeps(now time.Time, feedType int) *Reader {
	look := func(_ context.Context, _ string, _ []string, _ time.Duration, done func(broker.BriefQuote) bool) (broker.BriefQuote, error) {
		q := broker.BriefQuote{Last: 101, Close: 100, FeedType: feedType, ObservedAt: now}
		done(q)
		return q, nil
	}
	bars := make([]ibkrlib.HistoricalBar, 0, 60)
	for i := range 60 {
		d := now.AddDate(0, 0, i-59)
		bars = append(bars, ibkrlib.HistoricalBar{Date: d.Format("2006-01-02"), Time: d, Close: 100, High: 110, Low: 90})
	}
	return &Reader{
		snapshot: func(ctx context.Context, sym string, timeout time.Duration) quotes.BriefPrice {
			return quotes.BriefPriceOf(quotes.ReadTicksFrom(ctx, look, sym, timeout, nil))
		},
		history:  func(context.Context, string, int) ([]ibkrlib.HistoricalBar, error) { return bars, nil },
		logWarnf: func(string, ...any) {},
		now:      func() time.Time { return now },
	}
}

// A USD/JPY print the gateway has not typed is not a current reading: it ranks
// with a frozen one.
func TestUSDJPYWithoutAFeedNoticeIsNotOK(t *testing.T) {
	now := regimeRTHInstant(t)
	if got := readUSDJPY(t.Context(), feedNoticeDeps(now, 0)); got.Status == rpc.RegimeStatusOK {
		t.Errorf("USD/JPY with no feed notice: status %q, data type %q; want not ok", got.Status, got.DataType)
	}
	// The same print typed frozen and typed unknown must rank alike.
	frozen := readUSDJPY(t.Context(), feedNoticeDeps(now, 2))
	untyped := readUSDJPY(t.Context(), feedNoticeDeps(now, 0))
	if frozen.Status != untyped.Status {
		t.Errorf("status %q typed frozen, %q untyped; want the same", frozen.Status, untyped.Status)
	}
	// The control: a print on a live feed is ok.
	if got := readUSDJPY(t.Context(), feedNoticeDeps(now, 1)); got.Status != rpc.RegimeStatusOK {
		t.Errorf("USD/JPY on a live feed: status %q, want ok", got.Status)
	}
}
