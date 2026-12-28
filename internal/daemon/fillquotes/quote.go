// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fillquotes

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Read is what one exact-contract quote read returned.
type Read struct {
	Bid, Ask, Last   *float64
	BidSize, AskSize *int
	DataType         string
	QuoteAt          time.Time
}

// mid is the mid of a two-sided, non-crossed quote; nil otherwise.
func mid(bid, ask *float64) *float64 {
	if bid == nil || ask == nil || *bid <= 0 || *ask < *bid || math.IsNaN(*bid) || math.IsNaN(*ask) || math.IsInf(*bid, 0) || math.IsInf(*ask, 0) {
		return nil
	}
	return new((*bid + *ask) / 2)
}

func gap(quoteAt, eventAt time.Time) *int64 {
	if quoteAt.IsZero() || eventAt.IsZero() {
		return nil
	}
	return new(quoteAt.Sub(eventAt).Milliseconds())
}

// QuoteAtEvent describes the quote an order event was priced on: the
// preview quote at the previewed and send-attempted events, with the gap
// between the quote's own time and the event.
func QuoteAtEvent(q rpc.OrderQuoteSnapshot, eventAt time.Time) *rpc.FillQuote {
	if q.AsOf.IsZero() && q.Bid == nil && q.Ask == nil && q.Last == nil {
		return nil
	}
	quoteAt := q.PriceAt
	if quoteAt.IsZero() {
		quoteAt = q.AsOf
	}
	out := &rpc.FillQuote{Bid: q.Bid, Ask: q.Ask, Last: q.Last, BidSize: q.BidSize, AskSize: q.AskSize, DataType: q.DataType, QuoteAt: quoteAt.UTC(), ReadAt: q.AsOf.UTC()}
	out.Mid = mid(q.Bid, q.Ask)
	out.GapMS = gap(quoteAt, eventAt)
	if out.Mid != nil {
		out.Status = rpc.FillQuoteQuoted
	} else {
		out.Status, out.Reason = rpc.FillQuoteUnavailable, sidesReason(q.Bid, q.Ask)
	}
	return out
}

func sidesReason(bid, ask *float64) string {
	switch {
	case bid == nil && ask == nil:
		return "quote_unavailable"
	case bid == nil || ask == nil:
		return "quote_not_two_sided"
	default:
		return "quote_crossed"
	}
}

var ErrContractUnknown = errors.New("fill quote: contract id unknown")

// ErrCombination says a fill is a combination's own execution. The broker
// quotes a combination only by its legs, which the execution does not name; it
// reports each leg's fill beside it, and those are quoted.
var ErrCombination = errors.New("fill quote: a combination has no quote of its own")

// QuoteFromRead turns one read into the retained quote. A failed read is
// unavailable with its reason; a one-sided read keeps the side it has.
func QuoteFromRead(read Read, err error, eventAt, started, finished time.Time) rpc.FillQuote {
	out := rpc.FillQuote{ReadStartedAt: started.UTC(), ReadAt: finished.UTC()}
	if err != nil {
		out.Status = rpc.FillQuoteUnavailable
		switch {
		case errors.Is(err, ErrContractUnknown):
			out.Reason = "contract_unknown"
		case errors.Is(err, ErrCombination):
			out.Reason = "combination"
		case errors.Is(err, ibkrlib.ErrIBKRUnavailable):
			out.Reason = "broker_unavailable"
		case errors.Is(err, context.DeadlineExceeded):
			out.Reason = "timeout"
		default:
			out.Reason = "quote_read_failed"
		}
		return out
	}
	out.Bid, out.Ask, out.Last, out.BidSize, out.AskSize, out.DataType = read.Bid, read.Ask, read.Last, read.BidSize, read.AskSize, read.DataType
	out.QuoteAt = read.QuoteAt.UTC()
	out.GapMS = gap(read.QuoteAt, eventAt)
	out.Mid = mid(read.Bid, read.Ask)
	if out.Mid != nil {
		out.Status = rpc.FillQuoteQuoted
		return out
	}
	out.Status, out.Reason = rpc.FillQuoteUnavailable, sidesReason(read.Bid, read.Ask)
	return out
}
