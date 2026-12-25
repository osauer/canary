// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// snapshotTicks is the raw tick set one brief subscribe collected inside its
// budget, plus the gateway data-type and the price-tick observation instant.
//
// observedAt is when this process last accepted a positive price tick on the
// subscription, zero when none ever arrived. It is an arrival instant, not the
// instant the value was struck: under frozen mode the gateway re-sends the last
// known value on request, so a frozen quote's observedAt is essentially read
// time however old the value is. See [ibkrlib.Subscription.LastPriceTickAt].
type snapshotTicks struct {
	bid, ask, last, mark, closePx float64
	dataType                      string
	observedAt                    time.Time
	// refusal is the broker's refusal of the look: it does not supply the
	// instrument, or the login holds no quote right for it (brokerRefusal).
	refusal error
}

// snapshotQuote is a resolved snapshot price: the last → mid → bid → ask →
// mark → close ladder applied to a [snapshotTicks], carrying the same
// provenance; a price taken from the close is labelled prev_close.
// week52High is populated only by briefWith52WHigh; the plain price path
// never requests tick 165.
type snapshotQuote struct {
	price, prevClose, week52High float64
	dataType                     string
	observedAt                   time.Time
	// refusal is the broker's refusal of the look: it does not supply the
	// instrument, or the login holds no quote right for it (brokerRefusal).
	refusal error
}

// briefLook takes one brief look at a quote line by symbol: the broker
// connection's [broker.Snapshots], or the IBKR connector's own for callers
// that hold one.
type briefLook func(ctx context.Context, symbol string, fields []string, timeout time.Duration, done func(broker.BriefQuote) bool) (broker.BriefQuote, error)

// connectorLook is the brief look on an IBKR connector, the routine the
// IBKR broker connection serves.
func connectorLook(c *ibkrlib.Connector) briefLook {
	return func(ctx context.Context, symbol string, fields []string, timeout time.Duration, done func(broker.BriefQuote) bool) (broker.BriefQuote, error) {
		return brokerIBKR.BriefQuote(ctx, c, symbol, fields, timeout, done)
	}
}

// warnLook reports a failed look, except a broker refusal: that is a gap the
// caller names, not a fault.
func warnLook(warnf func(string, ...any), symbol string, err error) {
	if err != nil && warnf != nil && brokerRefusal(err) == nil {
		warnf("snapshot: SubscribeMarketData %s failed: %v", normSym(symbol), err)
	}
}

// brokerRefusal is err when it is the broker refusing an input outright: an
// instrument it does not supply, or a market the login holds no quote right
// for. Any other error, a fault to retry, is nil here.
func brokerRefusal(err error) error {
	if errors.Is(err, broker.ErrNotSupplied) {
		return err
	}
	if _, ok := errors.AsType[*broker.NoQuoteRightError](err); ok {
		return err
	}
	return nil
}

// briefSnapshotPriceWithClose wraps briefSnapshotFull and returns the
// price (last → mid → bid → ask → mark → close), the previous regular-
// session close (tick 9), the gateway data-type, and the tick observation
// instant. Same price-fallback ladder as briefSnapshotPrice — adds the close
// as a separate field so renderers can show day-over-day change without a
// second subscribe.
//
// Used by the regime VIX fetcher so the dashboard header can carry
// "VIX 18.4 −1.2%" alongside the term-structure ratio.
func briefSnapshotPriceWithClose(ctx context.Context, c *ibkrlib.Connector, symbol string, timeout time.Duration, warnf func(string, ...any)) snapshotQuote {
	if c == nil {
		return snapshotQuote{}
	}
	return priceWithClose(briefTicks(ctx, connectorLook(c), symbol, timeout, warnf))
}

// priceWithClose resolves a look's ticks to a price by the ladder above.
func priceWithClose(t snapshotTicks) snapshotQuote {
	if t.dataType == "" {
		t.dataType = "live"
	}
	var price float64
	switch {
	case t.last > 0:
		price = t.last
	case t.bid > 0 && t.ask > 0:
		price = (t.bid + t.ask) / 2
	case t.bid > 0:
		price = t.bid
	case t.ask > 0:
		price = t.ask
	case t.mark > 0:
		price = t.mark
	case t.closePx > 0:
		// The close tick is the previous regular session's close. It may
		// stand in for a missing print, but never under the feed's label.
		price, t.dataType = t.closePx, rpc.MarketDataPrevClose
	default:
		return snapshotQuote{refusal: t.refusal}
	}
	return snapshotQuote{price: price, prevClose: t.closePx, dataType: t.dataType, observedAt: t.observedAt}
}

// briefWith52WHigh asks for generic ticks 100/101/104 (option vol / OI / HV,
// irrelevant here) and 165 (Misc Stats) for the 52-week high, and keeps each
// tick's last positive value across reads.
func briefWith52WHigh(ctx context.Context, look briefLook, symbol string, timeout time.Duration, warnf func(string, ...any)) snapshotQuote {
	var out snapshotQuote
	var bid, ask, last, mark float64
	// 165 (Misc Stats) is the only addition over briefSnapshotFull's
	// list; the others are kept for API consistency with the
	// established subscribe pattern.
	_, err := look(ctx, symbol, []string{"100", "101", "104", "165"}, timeout, func(d broker.BriefQuote) bool {
		if d.Bid > 0 {
			bid = d.Bid
		}
		if d.Ask > 0 {
			ask = d.Ask
		}
		if d.Last > 0 {
			last = d.Last
		}
		if d.Mark > 0 {
			mark = d.Mark
		}
		if d.Close > 0 {
			out.prevClose = d.Close
		}
		if d.Week52High > 0 {
			out.week52High = d.Week52High
		}
		out.observedAt = d.ObservedAt
		// Capture dataType while the look still holds the line; once the
		// look releases it, the connector's symbol→reqID mapping can be
		// gone and the type would read "".
		if out.dataType == "" && (bid > 0 || ask > 0 || last > 0 || mark > 0 || out.prevClose > 0) {
			out.dataType = ibkrpoll.DataTypeName(d.FeedType)
		}
		// Done only when both the price triple is summarised AND
		// Week52High has arrived. On timeout the look ends and the caller
		// gets whatever did land (price may be set even if week52High
		// didn't).
		return (last > 0 || (bid > 0 && ask > 0) || mark > 0) && out.week52High > 0
	})
	warnLook(warnf, symbol, err)
	out.refusal = brokerRefusal(err)

	switch {
	case last > 0:
		out.price = last
	case bid > 0 && ask > 0:
		out.price = (bid + ask) / 2
	case bid > 0:
		out.price = bid
	case ask > 0:
		out.price = ask
	case mark > 0:
		out.price = mark
	case out.prevClose > 0:
		out.price, out.dataType = out.prevClose, rpc.MarketDataPrevClose
	}
	return out
}

// briefSnapshotFull takes one brief look at a symbol (brokerIBKR.BriefQuote),
// polls until a live tick (bid/ask/last/mark) lands, and returns the raw
// quintuple (bid, ask, last, mark, close) plus the gateway's data-type name
// (live, frozen, delayed, delayed-frozen, or "" when nothing arrived) and the
// tick observation instant. The data type is captured while the look still
// holds the line — once it releases the line, the connector's symbol→reqID
// mapping can be gone and the type would read "".
//
// Mark price (tick 37) is treated as a live tick because indices like
// VIX and SPX emit it as their only price — they don't trade so there
// is no bid/ask/last.
//
// Close (tick 9, the prior regular-session close) is captured on every
// poll iteration but does NOT terminate the wait. It is a backstop for
// instruments that emit no live tick within the budget — thin CBOE
// indices like VIX3M routinely send only close pre-open. On timeout the
// values from the last poll iteration are returned, which means close
// may be non-zero even when the live-tick predicate never fired;
// callers fall back to it as a last resort. The data-type field is
// populated regardless of which ticks landed so the renderer can
// truthfully label the row "frozen" instead of pretending it's live.
func briefSnapshotFull(ctx context.Context, c *ibkrlib.Connector, symbol string, timeout time.Duration, warnf func(string, ...any)) snapshotTicks {
	if c == nil {
		return snapshotTicks{}
	}
	return briefTicks(ctx, connectorLook(c), symbol, timeout, warnf)
}

// briefTicks is briefSnapshotFull over any brief look: each read replaces the
// ticks, and only a live tick ends the wait.
func briefTicks(ctx context.Context, look briefLook, symbol string, timeout time.Duration, warnf func(string, ...any)) snapshotTicks {
	var out snapshotTicks
	_, err := look(ctx, symbol, []string{"100", "101", "104"}, timeout, func(d broker.BriefQuote) bool {
		// Capture every tick we've seen so far; on timeout the final
		// iteration's values are what the caller observes.
		out.bid, out.ask, out.last, out.mark, out.closePx = d.Bid, d.Ask, d.Last, d.Mark, d.Close
		out.observedAt = d.ObservedAt
		if out.dataType == "" && (out.bid > 0 || out.ask > 0 || out.last > 0 || out.mark > 0 || out.closePx > 0) {
			// Capture data-type while the look still holds the line;
			// once the look releases it, the connector's symbol→reqID
			// mapping can be gone and the type would read "".
			out.dataType = ibkrpoll.DataTypeName(d.FeedType)
		}
		// Only a true live tick terminates the wait; close alone keeps
		// us polling so a slow bid/ask still wins if it lands in time.
		return out.bid > 0 || out.ask > 0 || out.last > 0 || out.mark > 0
	})
	warnLook(warnf, symbol, err)
	out.refusal = brokerRefusal(err)
	return out
}

func briefSnapshotFullHeld(ctx context.Context, c *ibkrlib.Connector, symbol string, timeout time.Duration) snapshotTicks {
	if c == nil {
		return snapshotTicks{}
	}
	sym := normSym(symbol)
	var out snapshotTicks
	_ = ibkrpoll.MarketData(ctx, c, sym, time.Now().Add(timeout), func(d *ibkrlib.MarketData) bool {
		// Capture every tick we've seen so far; on timeout the final
		// iteration's values are what the caller observes.
		out.bid, out.ask, out.last, out.mark, out.closePx = d.Bid, d.Ask, d.Last, d.MarkPrice, d.Close
		out.observedAt = d.LastPriceTickAt
		if out.dataType == "" && (out.bid > 0 || out.ask > 0 || out.last > 0 || out.mark > 0 || out.closePx > 0) {
			// Capture data-type while the subscription is still live;
			// once UnsubscribeMarketData fires (defer above), the
			// connector's symbol→reqID mapping is gone and the type
			// would always read "unknown".
			out.dataType = ibkrpoll.DataTypeName(c.MarketDataTypeForSymbol(sym))
		}
		// Only a true live tick terminates the wait; close alone keeps
		// us polling so a slow bid/ask still wins if it lands in time.
		return out.bid > 0 || out.ask > 0 || out.last > 0 || out.mark > 0
	})
	return out
}
