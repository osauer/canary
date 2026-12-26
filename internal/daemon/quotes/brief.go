// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quotes

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Ticks is the raw tick set one brief subscribe collected inside its
// budget, plus the gateway data-type and the price-tick observation instant.
//
// ObservedAt is when this process last accepted a positive price tick on the
// subscription, zero when none ever arrived. It is an arrival instant, not the
// instant the value was struck: under frozen mode the gateway re-sends the last
// known value on request, so a frozen quote's ObservedAt is essentially read
// time however old the value is. See [ibkrlib.Subscription.LastPriceTickAt].
type Ticks struct {
	Bid, Ask, Last, Mark, Close float64
	DataType                    string
	observedAt                  time.Time
	// Refusal is the broker's refusal of the look: it does not supply the
	// instrument, or the login holds no quote right for it (BrokerRefusal).
	refusal error
}

// BriefPrice is a resolved snapshot price: the last → mid → bid → ask →
// mark → close ladder applied to a [Ticks], carrying the same
// provenance; a price taken from the close is labelled prev_close.
// Week52High is populated only by With52WeekHigh; the plain price path
// never requests tick 165.
type BriefPrice struct {
	Price, PrevClose, Week52High float64
	DataType                     string
	ObservedAt                   time.Time
	// Refusal is the broker's refusal of the look: it does not supply the
	// instrument, or the login holds no quote right for it (BrokerRefusal).
	Refusal error
}

// Look takes one brief look at a quote line by symbol: the broker
// connection's [broker.Snapshots], or the IBKR connector's own for callers
// that hold one.
type Look func(ctx context.Context, symbol string, fields []string, timeout time.Duration, done func(broker.BriefQuote) bool) (broker.BriefQuote, error)

// connectorLook is the brief look on an IBKR connector, the routine the
// IBKR broker connection serves.
func connectorLook(c *ibkrlib.Connector) Look {
	return func(ctx context.Context, symbol string, fields []string, timeout time.Duration, done func(broker.BriefQuote) bool) (broker.BriefQuote, error) {
		return brokerIBKR.BriefQuote(ctx, c, symbol, fields, timeout, done)
	}
}

// warnLook reports a failed look, except a broker refusal: that is a gap the
// caller names, not a fault.
func warnLook(warnf func(string, ...any), symbol string, err error) {
	if err != nil && warnf != nil && BrokerRefusal(err) == nil {
		warnf("snapshot: SubscribeMarketData %s failed: %v", strings.ToUpper(strings.TrimSpace(symbol)), err)
	}
}

// BrokerRefusal is err when it is the broker refusing an input outright: an
// instrument it does not supply, or a market the login holds no quote right
// for. Any other error, a fault to retry, is nil here.
func BrokerRefusal(err error) error {
	if errors.Is(err, broker.ErrNotSupplied) {
		return err
	}
	if _, ok := errors.AsType[*broker.NoQuoteRightError](err); ok {
		return err
	}
	return nil
}

// ReadBriefPrice wraps ReadTicks and returns the price
// (last → mid → bid → ask → mark → close), the previous regular-
// session close (tick 9), the gateway data-type, and the tick observation
// instant. It keeps the close
// as a separate field so renderers can show day-over-day change without a
// second subscribe.
//
// Used by the regime VIX fetcher so the dashboard header can carry
// "VIX 18.4 −1.2%" alongside the term-structure ratio.
func ReadBriefPrice(ctx context.Context, c *ibkrlib.Connector, symbol string, timeout time.Duration, warnf func(string, ...any)) BriefPrice {
	if c == nil {
		return BriefPrice{}
	}
	return BriefPriceOf(ReadTicksFrom(ctx, connectorLook(c), symbol, timeout, warnf))
}

// BriefPriceOf resolves a look's ticks to a price by the ladder above. A
// price read before the gateway named its feed is labelled unknown, never live.
func BriefPriceOf(t Ticks) BriefPrice {
	t.DataType = cmp.Or(t.DataType, rpc.MarketDataUnknown)
	var price float64
	switch {
	case t.Last > 0:
		price = t.Last
	case t.Bid > 0 && t.Ask > 0:
		price = (t.Bid + t.Ask) / 2
	case t.Bid > 0:
		price = t.Bid
	case t.Ask > 0:
		price = t.Ask
	case t.Mark > 0:
		price = t.Mark
	case t.Close > 0:
		// The close tick is the previous regular session's close. It may
		// stand in for a missing print, but never under the feed's label.
		price, t.DataType = t.Close, rpc.MarketDataPrevClose
	default:
		return BriefPrice{Refusal: t.refusal}
	}
	return BriefPrice{Price: price, PrevClose: t.Close, DataType: t.DataType, ObservedAt: t.observedAt}
}

// ReadWith52WeekHigh asks for generic ticks 100/101/104 (option vol / OI / HV,
// irrelevant here) and 165 (Misc Stats) for the 52-week high, and keeps each
// tick's last positive value across reads.
func ReadWith52WeekHigh(ctx context.Context, look Look, symbol string, timeout time.Duration, warnf func(string, ...any)) BriefPrice {
	var out BriefPrice
	var bid, ask, last, mark float64
	// 165 (Misc Stats) is the only addition over Read's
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
			out.PrevClose = d.Close
		}
		if d.Week52High > 0 {
			out.Week52High = d.Week52High
		}
		out.ObservedAt = d.ObservedAt
		// Capture DataType while the look still holds the line; once the
		// look releases it, the connector's symbol→reqID mapping can be
		// gone and the type would read "".
		if out.DataType == "" && (bid > 0 || ask > 0 || last > 0 || mark > 0 || out.PrevClose > 0) {
			out.DataType = ibkrpoll.DataTypeName(d.FeedType)
		}
		// Done only when the price triple is summarised, the feed is settled
		// AND Week52High has arrived. On timeout the look ends and the caller
		// gets whatever did land (price may be set even if Week52High
		// didn't).
		return !d.FeedPending && (last > 0 || (bid > 0 && ask > 0) || mark > 0) && out.Week52High > 0
	})
	warnLook(warnf, symbol, err)
	out.Refusal = BrokerRefusal(err)

	switch {
	case last > 0:
		out.Price = last
	case bid > 0 && ask > 0:
		out.Price = (bid + ask) / 2
	case bid > 0:
		out.Price = bid
	case ask > 0:
		out.Price = ask
	case mark > 0:
		out.Price = mark
	case out.PrevClose > 0:
		out.Price, out.DataType = out.PrevClose, rpc.MarketDataPrevClose
	}
	if out.Price > 0 {
		out.DataType = cmp.Or(out.DataType, rpc.MarketDataUnknown)
	}
	return out
}

// ReadTicks takes one brief look at a symbol (brokerIBKR.BriefQuote),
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
func ReadTicks(ctx context.Context, c *ibkrlib.Connector, symbol string, timeout time.Duration, warnf func(string, ...any)) Ticks {
	if c == nil {
		return Ticks{}
	}
	return ReadTicksFrom(ctx, connectorLook(c), symbol, timeout, warnf)
}

// ReadTicksFrom is ReadTicks over any brief look: each read replaces the
// ticks, and only a live tick whose feed is settled ends the wait: the gateway
// can call a line live and correct it to frozen just after its price.
func ReadTicksFrom(ctx context.Context, look Look, symbol string, timeout time.Duration, warnf func(string, ...any)) Ticks {
	var out Ticks
	_, err := look(ctx, symbol, []string{"100", "101", "104"}, timeout, func(d broker.BriefQuote) bool {
		// Capture every tick we've seen so far; on timeout the final
		// iteration's values are what the caller observes.
		out.Bid, out.Ask, out.Last, out.Mark, out.Close = d.Bid, d.Ask, d.Last, d.Mark, d.Close
		out.observedAt = d.ObservedAt
		if out.DataType == "" && (out.Bid > 0 || out.Ask > 0 || out.Last > 0 || out.Mark > 0 || out.Close > 0) {
			// Capture data-type while the look still holds the line;
			// once the look releases it, the connector's symbol→reqID
			// mapping can be gone and the type would read "".
			out.DataType = ibkrpoll.DataTypeName(d.FeedType)
		}
		// Only a true live tick on a settled feed terminates the wait; close
		// alone keeps us polling so a slow bid/ask still wins if it lands in
		// time.
		return !d.FeedPending && (out.Bid > 0 || out.Ask > 0 || out.Last > 0 || out.Mark > 0)
	})
	warnLook(warnf, symbol, err)
	out.refusal = BrokerRefusal(err)
	return out
}

// ReadHeldTicks is ReadTicks over a line the caller already holds.
func ReadHeldTicks(ctx context.Context, c *ibkrlib.Connector, symbol string, timeout time.Duration) Ticks {
	if c == nil {
		return Ticks{}
	}
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	var out Ticks
	_ = ibkrpoll.MarketData(ctx, c, sym, time.Now().Add(timeout), func(d *ibkrlib.MarketData) bool {
		// Capture every tick we've seen so far; on timeout the final
		// iteration's values are what the caller observes.
		out.Bid, out.Ask, out.Last, out.Mark, out.Close = d.Bid, d.Ask, d.Last, d.MarkPrice, d.Close
		out.observedAt = d.LastPriceTickAt
		feed, settled := c.SettledMarketDataType(sym)
		if out.DataType == "" && settled && (out.Bid > 0 || out.Ask > 0 || out.Last > 0 || out.Mark > 0 || out.Close > 0) {
			// Capture data-type while the subscription is still live;
			// once UnsubscribeMarketData fires (defer above), the
			// connector's symbol→reqID mapping is gone and the type
			// would always read "unknown".
			out.DataType = ibkrpoll.DataTypeName(feed)
		}
		// Only a true live tick on a settled feed terminates the wait; close
		// alone keeps us polling so a slow bid/ask still wins if it lands in
		// time.
		return settled && (out.Bid > 0 || out.Ask > 0 || out.Last > 0 || out.Mark > 0)
	})
	return out
}
