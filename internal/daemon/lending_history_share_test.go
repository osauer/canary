// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// The lending screen and the chart worker draw on one paced history budget.
// While a chart somebody reads waits for its turn, the lending worker leaves
// that budget alone except for one read per lendingHistoryYield; once no
// chart waits it reads at its own pace again. Synthetic names.
func TestLendingHistoryYieldsToWaitingCharts(t *testing.T) {
	start := time.Now().UTC()
	for _, tc := range []struct {
		name    string
		reads   bool
		yielded bool
	}{
		{"a chart being read waits", true, true},
		{"nobody reads a chart", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := start
			s := &Server{now: func() time.Time { return now }}
			if tc.reads {
				s.charts().rememberMarketHistory(rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "CHART", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "1D"})
			}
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
