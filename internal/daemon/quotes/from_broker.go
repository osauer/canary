// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quotes

import (
	"strings"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
)

// FromBroker maps a seam quote to the wire. A value OpenD did not send stays nil.
func FromBroker(contract rpc.ContractParams, q *broker.Quote) *rpc.Quote {
	positive := func(v float64) *float64 {
		if v > 0 {
			return &v
		}
		return nil
	}
	symbol := contract.Symbol
	if _, listed, coded := strings.Cut(symbol, "."); coded {
		symbol = listed
	}
	out := &rpc.Quote{
		Symbol:       symbol,
		Contract:     contract,
		IVStatus:     "unavailable",
		DataType:     "live",
		FeedType:     "live",
		Delivery:     deliveryOf(q),
		ReceivedAt:   q.Timestamp,
		AsOf:         q.Timestamp,
		Bid:          positive(q.Bid),
		Ask:          positive(q.Ask),
		Last:         positive(q.Last),
		Price:        positive(q.Last),
		PriceSource:  "last",
		PriceAt:      q.LastAt,
		QuotePrice:   positive(q.Last),
		QuotePriceAt: q.LastAt,
		PrevClose:    positive(q.Close),
		DayOpen:      positive(q.Open),
		DayHigh:      positive(q.High),
		DayLow:       positive(q.Low),
	}
	if q.VolumeObserved {
		out.Volume = new(q.Volume)
	}
	if q.BidSize > 0 {
		out.BidSize = new(q.BidSize)
	}
	if q.AskSize > 0 {
		out.AskSize = new(q.AskSize)
	}
	if out.Last != nil && out.PrevClose != nil {
		change := *out.Last - *out.PrevClose
		out.Change = &change
		out.ChangePct = new(change / *out.PrevClose * 100)
	}
	return out
}

// deliveryOf is the wire's delivery word for a seam quote.
func deliveryOf(q *broker.Quote) string {
	if q == nil {
		return ""
	}
	return q.Delivery
}
