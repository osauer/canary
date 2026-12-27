// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// The gateway can call a new line live, send its last price and only then call
// it frozen. No order is priced from such a line and no quote calls it live;
// once the line really is live, both work.
func TestSimulatedTWSCorrectedFeedPricesNoOrder(t *testing.T) {
	clearSimulationAtEnd(t)
	now := time.Now()
	marketcal.SimulateSession(marketcal.MarketUSEquity, marketcal.Window{Open: now.Add(-time.Hour), Close: now.Add(6 * time.Hour)})
	d := startSimDesk(t, twssim.Options{}, true)
	stock := rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"}
	preview := func() (rpc.OrderPreviewResult, *rpc.Error) {
		return dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{
			Action: "BUY", Contract: stock, Quantity: 1, OrderType: "LMT", Strategy: "patient-limit", TIF: "DAY"})
	}
	feedOf := func(c rpc.ContractParams) string {
		t.Helper()
		q, rerr := dispatchJSON[rpc.Quote](t, d.srv, rpc.MethodQuoteSnapshot, rpc.QuoteSnapshotParams{Contract: c, TimeoutMs: 5000})
		if rerr != nil {
			t.Fatalf("quote %s: %+v", c.Symbol, rerr)
		}
		return q.DataType
	}
	set := func(feed string) {
		t.Helper()
		if err := d.sim.SetFeed(planSYNA, feed); err != nil {
			t.Fatal(err)
		}
	}

	set(twssim.FeedCorrectedFrozen)
	if got := feedOf(stock); got != rpc.MarketDataFrozen {
		t.Errorf("a line corrected to frozen was quoted as %q", got)
	}
	if _, rerr := preview(); rerr == nil || !strings.Contains(rerr.Message, "patient-limit requires") {
		t.Errorf("a preview on a line corrected to frozen: %+v, want its quote refused", rerr)
	}

	set(twssim.FeedLive)
	if got := feedOf(stock); got != rpc.MarketDataLive {
		t.Errorf("a live line was quoted as %q", got)
	}
	if _, rerr := preview(); rerr != nil {
		t.Errorf("a preview on a live line: %+v", rerr)
	}
}
