// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quotes

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// usdJPY is the simulator's USD.JPY contract.
const usdJPY = 15016059

func simLine(t *testing.T, feed string) *ibkrlib.Connector {
	t.Helper()
	sim := twssim.Start(t, twssim.Options{})
	if err := sim.SetFeed(usdJPY, feed); err != nil {
		t.Fatal(err)
	}
	base := ibkrlib.DefaultConfig()
	base.Host, base.Port, base.ClientID = "127.0.0.1", sim.Port(), 41
	base.UseTLS, base.EnableTLSFallback = false, false
	c := ibkrlib.NewConnector(&ibkrlib.ConnectorConfig{BaseConfig: base})
	if err := c.Start(t.Context()); err != nil {
		t.Fatalf("start connector: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	return c
}

// On a closed market the gateway can call a line live, send its last price and
// only then call it frozen. A brief look takes the correction, not the first
// word; a line that stays live is live.
func TestBriefLooksTakeTheCorrectedFeed(t *testing.T) {
	for _, tc := range []struct{ feed, want string }{
		{twssim.FeedCorrectedFrozen, rpc.MarketDataFrozen},
		{twssim.FeedLive, rpc.MarketDataLive},
		{twssim.FeedDelayed, rpc.MarketDataDelayed},
	} {
		t.Run(tc.feed, func(t *testing.T) {
			c := simLine(t, tc.feed)
			if got := ReadBriefPrice(t.Context(), c, "USD.JPY", 5*time.Second, nil); got.Price <= 0 || got.DataType != tc.want {
				t.Errorf("brief price %v labelled %q, want a price labelled %q", got.Price, got.DataType, tc.want)
			}
			release, err := c.AcquireBriefQuote(t.Context(), "USD.JPY", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			if got := ReadHeldTicks(t.Context(), c, "USD.JPY", 5*time.Second); got.DataType != tc.want {
				t.Errorf("a line just opened and held: labelled %q, want %q", got.DataType, tc.want)
			}
			// The line has settled: a second read of it does not wait again.
			start := time.Now()
			ReadHeldTicks(t.Context(), c, "USD.JPY", 5*time.Second)
			if took := time.Since(start); took > 250*time.Millisecond {
				t.Errorf("a settled line took %v to read", took)
			}
		})
	}
}

// A look whose time runs out before the feed is settled has a price of unknown
// freshness, not a live one.
func TestBriefLookOutOfTimeIsNotLive(t *testing.T) {
	c := simLine(t, twssim.FeedLive)
	// The contract is resolved once, so the short look spends its time on the
	// line.
	ReadBriefPrice(t.Context(), c, "USD.JPY", 5*time.Second, nil)
	got := ReadBriefPrice(t.Context(), c, "USD.JPY", 200*time.Millisecond, nil)
	if got.Price <= 0 || got.DataType != rpc.MarketDataUnknown {
		t.Errorf("price %v labelled %q, want a price labelled unknown", got.Price, got.DataType)
	}
}
