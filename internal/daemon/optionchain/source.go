// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"context"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Source is what a chain read takes from the daemon.
type Source struct {
	// Connector is the ready broker connection, nil while there is none;
	// Unavailable is the error that says so.
	Connector   func() *ibkrlib.Connector
	Unavailable func() error
	// Hold keeps the underlying's shared line open while its ticks are read.
	// Nil opens a line for the read alone.
	Hold func(ctx context.Context, symbol string) (release func(), err error)
	// Quote is the daemon's own quote, asked when the ticks carry no price.
	Quote func(context.Context, rpc.QuoteSnapshotParams) (*rpc.Quote, error)
	// Clock is the daemon's clock. Waits and deadlines run on real time.
	Clock func() time.Time
	// IVs keeps each expiry's volatility between reads.
	IVs          *quotes.ExpiryIVCache
	Infof, Warnf func(string, ...any)
}

func badRequest(msg string) error { return &rpc.BadRequest{Message: msg} }

func normSymbol(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

// Spot is the underlying's price a chain is laid out around: its ticks, else
// its quote, else, while the market is closed, its last daily close. The zero
// Spot is no price.
func (src Source) Spot(ctx context.Context, c *ibkrlib.Connector, symbol string, timeout time.Duration) Spot {
	sym := normSymbol(symbol)
	if sym == "" {
		return Spot{}
	}
	if spot := src.tickSpot(ctx, c, sym, timeout); spot.Price > 0 {
		return spot
	}
	if spot := src.quoteSpot(ctx, sym, timeout); spot.Price > 0 {
		return spot
	}
	if px, feedType := historicalSpot(ctx, c, sym, timeout, src.Clock()); px > 0 {
		return Spot{
			Price:    px,
			DataType: rpc.MarketDataPrevClose,
			FeedType: feedType,
			Source:   "historical_close",
			AsOf:     src.Clock(),
		}
	}
	return Spot{}
}

func (src Source) tickSpot(ctx context.Context, c *ibkrlib.Connector, symbol string, timeout time.Duration) Spot {
	if src.Hold == nil {
		return spotFromTicks(quotes.ReadTicks(ctx, c, symbol, timeout, src.Warnf), src.Clock())
	}
	release, err := src.Hold(ctx, symbol)
	if err != nil {
		return Spot{}
	}
	defer release()
	return spotFromTicks(quotes.ReadHeldTicks(ctx, c, symbol, timeout), src.Clock())
}

func (src Source) quoteSpot(ctx context.Context, symbol string, timeout time.Duration) Spot {
	timeoutMs := int(timeout / time.Millisecond)
	if timeoutMs <= 0 {
		timeoutMs = int((5 * time.Second) / time.Millisecond)
	}
	q, err := src.Quote(ctx, rpc.QuoteSnapshotParams{
		Contract:  rpc.ContractParams{Symbol: symbol},
		TimeoutMs: timeoutMs,
	})
	if err != nil {
		return Spot{}
	}
	return spotFromQuote(q)
}
