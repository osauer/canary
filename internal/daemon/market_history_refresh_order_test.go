// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// A series a reader keeps asking for is refreshed ahead of series nobody has
// asked for in hours, however many are followed and however long each paced
// read takes. The worker once walked its sixty-odd series in key order once
// per sweep while paced reads stretched the sweep past twenty minutes, so
// SPX and SPY, late in the key order and read by market.read every thirty
// seconds, went 23 minutes unrefreshed while VIX, early in it, stayed
// current. Synthetic series; the clock is the test's.
func TestMarketHistoryRefreshServesTheSeriesBeingReadFirst(t *testing.T) {
	now := time.Date(2026, 9, 23, 15, 0, 0, 0, time.UTC)
	h := testCharts(nil, "")
	h.Clock = func() time.Time { return now }
	h.Cache.interest = map[string]marketHistoryInterest{}
	follow := func(symbol string, asked time.Time) string {
		p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: symbol, SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "1D"}
		key, normalized, err := h.marketHistoryIdentity(p)
		if err != nil {
			t.Fatal(err)
		}
		h.Cache.interest[key] = marketHistoryInterest{Params: normalized, Until: asked.Add(marketHistoryInterestFor)}
		return key
	}
	for i := range 20 {
		follow(fmt.Sprintf("OLD%02d", i), now.Add(-time.Duration(i+1)*time.Hour))
	}
	read := follow("READ", now)
	var calls []string
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	request := func(_ context.Context, p rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
		calls = append(calls, p.Contract.Symbol)
		now = now.Add(20 * time.Second) // one paced read
		// market.read asks for its series again on its next read.
		item := h.Cache.interest[read]
		item.Until = now.Add(marketHistoryInterestFor)
		h.Cache.interest[read] = item
		if len(calls) == 60 {
			cancel()
		}
		return &rpc.MarketHistoryResult{}, nil
	}
	h.refreshDueWith(ctx, request)
	gap, seen := 0, map[string]bool{}
	for i, symbol := range calls {
		seen[symbol] = true
		if symbol == "READ" {
			gap = 0
			continue
		}
		if gap++; gap > 2 {
			t.Fatalf("call %d: the series being read waited behind %d others: %v", i, gap, calls[:i+1])
		}
	}
	if calls[0] != "READ" || len(seen) != 21 {
		t.Fatalf("first %s; %d of 21 series refreshed: %v", calls[0], len(seen), calls)
	}
}

func TestHistoryRefreshBackoffBeginsAfterSlowFailure(t *testing.T) {
	now := time.Now().UTC()
	h := testCharts(nil, "")
	h.Clock = func() time.Time { return now }
	p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "SYNTHETIC", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "1M"}
	h.rememberMarketHistory(p)
	key, _, err := h.marketHistoryIdentity(p)
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	request := func(context.Context, rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
		reads++
		if reads == 1 {
			// A background read can spend most of its four-minute budget
			// waiting on the historical pacing lane before it fails.
			now = now.Add(3 * time.Minute)
			return nil, context.DeadlineExceeded
		}
		return &rpc.MarketHistoryResult{Cache: &rpc.MarketHistoryCache{Selected: "ibkr"}}, nil
	}
	h.refreshMarketHistoryInterest(t.Context(), key, request)
	if item := h.Cache.interest[key]; item.Failures != 1 || !item.RetryAt.Equal(now.Add(time.Minute)) {
		t.Errorf("slow failure must retain the existing one-minute cooldown after completion: %+v; completed=%s", item, now)
	}
	now = now.Add(30 * time.Second)
	h.refreshMarketHistoryInterest(t.Context(), key, request)
	if reads != 1 {
		t.Fatalf("next worker tick retried before the post-failure cooldown: reads=%d", reads)
	}
	now = now.Add(30 * time.Second)
	h.refreshMarketHistoryInterest(t.Context(), key, request)
	if item := h.Cache.interest[key]; reads != 2 || item.Failures != 0 || !item.RetryAt.IsZero() {
		t.Fatalf("due successful read must clear the failure streak: reads=%d, item=%+v", reads, item)
	}
}

// The lending worker leaves the paced history budget to a chart somebody
// reads that waits for its turn, for as long as it waits: ninety seconds of
// that worker's two-second ticks.
func TestMarketHistoryWaitingNamesOnlyAChartBeingRead(t *testing.T) {
	start := time.Date(2026, 9, 23, 15, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		item  marketHistoryInterest
		waits bool
	}{
		{"a chart being read waits", marketHistoryInterest{Until: start.Add(marketHistoryInterestFor)}, true},
		{"the chart was just served", marketHistoryInterest{Until: start.Add(marketHistoryInterestFor), TriedAt: start.Add(time.Minute)}, false},
		{"the chart backs off after a failure", marketHistoryInterest{Until: start.Add(marketHistoryInterestFor), RetryAt: start.Add(time.Hour)}, false},
		{"nobody reads the chart", marketHistoryInterest{Until: start.Add(marketHistoryInterestFor - time.Hour)}, false},
	} {
		h := testCharts(nil, "")
		h.Cache.interest = map[string]marketHistoryInterest{"chart": tc.item}
		for tick := range 45 {
			if now := start.Add(time.Duration(tick) * 2 * time.Second); h.marketHistoryWaiting(now) != tc.waits {
				t.Fatalf("%s: waiting at %s = %v", tc.name, now.Format(time.TimeOnly), !tc.waits)
			}
		}
	}
}
