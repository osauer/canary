// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"sync"
	"testing"
)

// A stream opened between a brief read's look for a line and its own
// subscribe is the stream's line, not the brief read's: releasing the brief
// read must leave it in place.
func TestBriefQuoteReleaseKeepsAStreamOpenedWhileItSubscribed(t *testing.T) {
	t.Parallel()
	c := NewConnector(nil)
	c.briefQuoteOpenHook = func() {
		if err := c.SubscribeMarketData(context.Background(), "SPY", nil); err != nil {
			t.Errorf("stream subscribe: %v", err)
		}
	}
	release, err := c.AcquireBriefQuote(context.Background(), "SPY", nil)
	if err != nil {
		t.Fatalf("AcquireBriefQuote: %v", err)
	}
	release()
	if _, ok := c.MarketDataForSymbol("SPY"); !ok {
		t.Fatal("releasing the brief read cancelled the stream that opened the line")
	}
}

// Brief reads that come and go beside a streaming subscriber never take its
// line away while it holds it.
func TestBriefQuoteReleaseNeverCancelsAHeldStream(t *testing.T) {
	t.Parallel()
	c := NewConnector(nil)
	ctx := context.Background()
	const rounds = 2000
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range rounds {
				release, err := c.AcquireBriefQuote(ctx, "SPY", nil)
				if err != nil {
					t.Errorf("AcquireBriefQuote: %v", err)
					return
				}
				release()
			}
		})
	}
	wg.Go(func() {
		for i := range rounds {
			if err := c.SubscribeMarketData(ctx, "SPY", nil); err != nil {
				t.Errorf("stream subscribe: %v", err)
				return
			}
			if _, ok := c.MarketDataForSymbol("SPY"); !ok {
				t.Errorf("round %d: a brief release cancelled the stream's line while the stream held it", i)
				return
			}
			_ = c.UnsubscribeMarketData("SPY")
		}
	})
	wg.Wait()
}
