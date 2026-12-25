// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fillquotes

import (
	"math"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// session stands for the broker session a poll came from. It has a size, so
// that two of them never share an address.
type session struct{ _ int }

var testAt = time.Date(2026, 9, 5, 12, 0, 5, 0, time.UTC)

func closeTo(got, want float64) bool { return math.Abs(got-want) < 1e-9 }

func testRecords() []rpc.FillQuoteRecord {
	at := testAt
	quoted := func(bid, ask float64, gap int64) rpc.FillQuote {
		return rpc.FillQuote{Status: rpc.FillQuoteQuoted, Bid: &bid, Ask: &ask, Mid: new((bid + ask) / 2), DataType: rpc.MarketDataLive, QuoteAt: at.Add(time.Duration(gap) * time.Millisecond), GapMS: &gap}
	}
	return []rpc.FillQuoteRecord{
		{Version: 1, ExecID: "e3", Source: rpc.FillQuoteSourceBroker, Seen: rpc.FillQuoteSeenPoll, Mode: "paper",
			Contract: rpc.ContractParams{ConID: 900003, Symbol: "BBB", SecType: "STK", Currency: "USD", Multiplier: 1}, Side: rpc.OrderActionBuy, Quantity: 10, Price: 5,
			ExecTime: at.Add(time.Hour), ObservedAt: at.Add(time.Hour), Quote: rpc.FillQuote{Status: rpc.FillQuoteUnavailable, Reason: "timeout"}},
		{Version: 1, ExecID: "e1", Source: rpc.FillQuoteSourceCanary, Seen: rpc.FillQuoteSeenCallback, Mode: "paper", OrderRef: "synthetic-ref",
			Contract: rpc.ContractParams{ConID: 900001, Symbol: "SYNX", SecType: "OPT", Currency: "USD", LocalSymbol: "SYNX  261016C00100000", Expiry: "20261016", Strike: 100, Right: "C", Multiplier: 100},
			Side:     rpc.OrderActionBuy, Quantity: 2, Price: 1.30, ExecTime: at, ObservedAt: at, Quote: quoted(1.20, 1.30, 800), BaseCurrency: "EUR", FXRate: new(0.9), FXSource: "cache"},
		{Version: 1, ExecID: "e2", Source: rpc.FillQuoteSourceCanary, Seen: rpc.FillQuoteSeenCallback, Mode: "paper", OrderRef: "synthetic-ref-2",
			Contract: rpc.ContractParams{ConID: 900002, Symbol: "AAA", SecType: "STK", Currency: "USD", Multiplier: 1},
			Side:     rpc.OrderActionSell, Quantity: 100, Price: 10.40, ExecTime: at.Add(5 * time.Minute), ObservedAt: at.Add(5 * time.Minute), Quote: quoted(10.40, 10.60, 1200), BaseCurrency: "EUR", FXRate: new(0.9), FXSource: "live"},
		{Version: 1, ExecID: "e4", Source: rpc.FillQuoteSourceBroker, Seen: rpc.FillQuoteSeenPoll, Mode: "paper",
			Contract: rpc.ContractParams{ConID: 900004, Symbol: "SYNX", SecType: "OPT", Currency: "USD", Expiry: "20261120", Strike: 90, Right: "P"},
			Side:     rpc.OrderActionSell, Quantity: 1, Price: 2.00, ExecTime: at.AddDate(0, 1, 0), ObservedAt: at.AddDate(0, 1, 0), Quote: quoted(1.90, 2.10, 300), BaseCurrency: "EUR", FXRate: new(0.9)},
	}
}
