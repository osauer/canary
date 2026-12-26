// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A spot whose feed the gateway has not named is labelled unknown, never live.
func TestSpotWithoutAFeedNoticeIsNotLive(t *testing.T) {
	now := time.Date(2026, 11, 18, 16, 0, 0, 0, time.UTC)
	if got := spotFromTicks(quotes.Ticks{Last: 10}, now); got.Price != 10 || got.DataType != rpc.MarketDataUnknown {
		t.Errorf("untyped ticks: price %v, data type %q; want 10 and unknown", got.Price, got.DataType)
	}
	if got := spotFromTicks(quotes.Ticks{Last: 10, DataType: rpc.MarketDataLive}, now); got.DataType != rpc.MarketDataLive {
		t.Errorf("live ticks: data type %q, want live", got.DataType)
	}
	if got := spotFromQuote(&rpc.Quote{Price: new(10.0)}); got.DataType != rpc.MarketDataUnknown {
		t.Errorf("untyped quote: data type %q, want unknown", got.DataType)
	}
}
