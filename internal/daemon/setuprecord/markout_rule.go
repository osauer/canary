// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setuprecord

import (
	"math"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// MaxMarkoutQuoteAge is the oldest quote, measured at the target, a capture may use.
const MaxMarkoutQuoteAge = 60 * time.Second

// MarkoutQuote is one exact-contract read. AsOf is the older of the two
// side receipts on the request-owned subscription and is zero when the feed
// does not establish source freshness (frozen, delayed or cached sides).
type MarkoutQuote struct {
	Bid, Ask         *float64
	BidSize, AskSize *float64
	AsOf             time.Time
	DataType         string
	ReadStartedAt    time.Time
	ReadAt           time.Time
}

// ResolveMarkout resolves one pending target against one read. The
// quote must be live, two-sided, finite, positive and non-crossed, at or
// before the target and no older than 60 seconds there, with displayed size
// on the marking side covering the fill quantity. Otherwise the target is
// missing with the first failing condition and carries no prices.
func ResolveMarkout(t rpc.SetupMarkoutTarget, q MarkoutQuote, now time.Time) rpc.SetupMarkoutTarget {
	t.ReadStartedAt, t.ReadAt, t.DataType = q.ReadStartedAt.UTC(), q.ReadAt.UTC(), q.DataType
	if !q.AsOf.IsZero() {
		t.QuoteAsOf = q.AsOf.UTC()
	}
	markSize := q.BidSize
	if t.Side == rpc.OrderActionSell {
		markSize = q.AskSize
	}
	reason := ""
	switch {
	case q.Bid == nil || q.Ask == nil:
		reason = "quote_not_two_sided"
	case !positiveFinite(*q.Bid) || !positiveFinite(*q.Ask):
		reason = "quote_not_positive_finite"
	case *q.Ask < *q.Bid:
		reason = "quote_crossed"
	case q.DataType != rpc.MarketDataLive:
		reason = "quote_not_live"
	case q.AsOf.IsZero():
		reason = "quote_time_unavailable"
	case q.AsOf.After(t.TargetAt):
		reason = "quote_after_target"
	case t.TargetAt.Sub(q.AsOf) > MaxMarkoutQuoteAge:
		reason = "quote_too_old"
	case markSize == nil || !positiveFinite(*markSize):
		reason = "displayed_size_unavailable"
	case *markSize < t.FillQuantity:
		reason = "displayed_size_insufficient"
	case t.Side != rpc.OrderActionBuy && t.Side != rpc.OrderActionSell:
		reason = "fill_side_unknown"
	case t.Contract.Multiplier <= 0:
		reason = "multiplier_unknown"
	}
	if reason != "" {
		return MissingMarkout(t, reason, now)
	}
	mark, signed := *q.Bid, t.FillQuantity
	if t.Side == rpc.OrderActionSell {
		mark, signed = *q.Ask, -t.FillQuantity
	}
	markout := math.Round((mark-t.FillPrice)*signed*float64(t.Contract.Multiplier)*1e6) / 1e6
	t.Status, t.Reason, t.ResolvedAt = rpc.SetupMarkoutCaptured, "", now.UTC()
	t.Bid, t.Ask = new(*q.Bid), new(*q.Ask)
	t.BidSize, t.AskSize = cloneFloat64Ptr(q.BidSize), cloneFloat64Ptr(q.AskSize)
	t.MarkPrice, t.Markout = new(mark), new(markout)
	return t
}

// MarkoutKey names one target: its order, its execution and its horizon.
func MarkoutKey(t rpc.SetupMarkoutTarget) string {
	return t.OrderRef + "\x00" + t.ExecID + "\x00" + t.Horizon
}

// MissingMarkout is the target resolved without a price, for the reason given.
func MissingMarkout(t rpc.SetupMarkoutTarget, reason string, now time.Time) rpc.SetupMarkoutTarget {
	t.Status = rpc.SetupMarkoutMissing
	t.Reason = reason
	t.ResolvedAt = now.UTC()
	t.Bid, t.Ask, t.BidSize, t.AskSize, t.MarkPrice, t.Markout = nil, nil, nil, nil, nil, nil
	return t
}
