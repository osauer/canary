// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
)

// The lending screen and the chart worker draw on one paced history budget.
// While a chart somebody reads waits for its turn, the lending worker leaves
// that budget alone except for one read per lendingHistoryYield; once no
// chart waits it reads at its own pace again. Synthetic names and clock.
func TestLendingHistoryYieldsToWaitingCharts(t *testing.T) {
	start := time.Date(2026, 9, 23, 15, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		item    marketHistoryInterest
		yielded bool
	}{
		{"a chart being read waits", marketHistoryInterest{Until: start.Add(marketHistoryInterestFor)}, true},
		{"the chart was just served", marketHistoryInterest{Until: start.Add(marketHistoryInterestFor), TriedAt: start.Add(time.Minute)}, false},
		{"the chart backs off after a failure", marketHistoryInterest{Until: start.Add(marketHistoryInterestFor), RetryAt: start.Add(time.Hour)}, false},
		{"nobody reads the chart", marketHistoryInterest{Until: start.Add(marketHistoryInterestFor - time.Hour)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := start
			s := &Server{now: func() time.Time { return now }}
			s.marketCaches.marketData.interest = map[string]marketHistoryInterest{"chart": tc.item}
			s.marketCaches.lendingMarket.verdicts = map[int]time.Time{}
			s.marketCaches.lendingMarket.entries = map[string]lendingMarketEntry{}
			for i := range 26 {
				symbol := "L" + string(rune('A'+i))
				s.marketCaches.lendingMarket.entries[symbol] = lendingMarketEntry{
					contract: rpc.ContractParams{Symbol: symbol, ConID: i + 1, SecType: "STK", Exchange: "SMART", Currency: "USD"},
					family:   "lending", until: start.Add(24 * time.Hour),
				}
			}
			reads := 0
			read := func(_ context.Context, e lendingMarketEntry) (rpc.LendingMarketRow, rpc.LendingMarketRow, error) {
				reads++
				return rpc.LendingMarketRow{Contract: e.contract}, rpc.LendingMarketRow{}, nil
			}
			// Ninety seconds of the worker's two-second ticks.
			for range 45 {
				s.refreshLendingMarketOnce(t.Context(), read)
				now = now.Add(2 * time.Second)
			}
			if tc.yielded && reads != 2 {
				t.Fatalf("%d lending history reads in 90 s while a chart waits, want 2", reads)
			}
			if !tc.yielded && reads != 26 {
				t.Fatalf("%d of 26 lending names read with no chart waiting", reads)
			}
		})
	}
}
