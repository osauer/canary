// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/config"
	"github.com/osauer/canary/v4/internal/rpc"
)

// A bounded-limit order prices from the bid and ask alone, so its preview
// reads a quote judged by when those sides arrived, not by the last trade: a
// thinly traded option with a live market and an hour-old trade was refused
// quote_stale at every send.
func TestBoundedLimitPreviewJudgesTheSidesNotTheLastTrade(t *testing.T) {
	bound := &rpc.OrderBoundedLimit{Concession: 0.5, WorstPrice: 0.5, MaxSpreadPctOfMid: 50}
	if !previewPricesFromSides(rpc.OrderPreviewParams{Strategy: rpc.OrderStrategyBoundedLimit, Bounded: bound}) {
		t.Fatal("a bounded-limit preview reads the last-trade quote")
	}
	if previewPricesFromSides(rpc.OrderPreviewParams{Strategy: rpc.OrderStrategyExplicitLimit}) {
		t.Fatal("an explicit-limit preview waits for both sides")
	}
	for _, params := range []rpc.OrderPreviewParams{{}, {Strategy: rpc.OrderStrategyPatientLimit}} {
		if !previewPricesFromSides(params) {
			t.Fatal("a patient midpoint preview reads the last-trade quote")
		}
	}
	for _, params := range []rpc.OrderPreviewParams{{LimitPrice: new(1.0)}, {OrderType: rpc.OrderTypeTRAIL}, {OrderType: rpc.OrderTypeTRAILLIMIT}} {
		if previewPricesFromSides(params) {
			t.Fatal("a fixed price or trailing order waits for both sides")
		}
	}
	now := optionExitTestTime()
	contract := rpc.ContractParams{ConID: 900001, Symbol: "SYNTH", SecType: "OPT", Currency: "USD", Multiplier: 100}
	quote := func() *rpc.Quote {
		return &rpc.Quote{Symbol: contract.Symbol, Contract: contract, Bid: new(1.0), Ask: new(1.05), Last: new(1.1),
			TradeAt: now.Add(-time.Hour), PriceAt: now.Add(-time.Hour), DataType: rpc.MarketDataLive, AsOf: now}
	}
	s := &Server{}
	byTrade := quote()
	s.decorateExactPreviewQuote(byTrade, contract)
	if _, err := boundedLimitPrice(rpc.OrderActionSell, bound, nil, contract, orderQuoteSnapshotFromQuote(byTrade)); !previewRefusedWith(err, previewQuoteStaleCode) {
		t.Fatalf("premise: the last-trade snapshot of an hour-old trade is not refused quote_stale: %v", err)
	}
	sides := s.exactBidAskQuoteSnapshot(quote(), contract, now.Add(-3*time.Second), now.Add(-2*time.Second), now.Add(-time.Second))
	if _, err := boundedLimitPrice(rpc.OrderActionSell, bound, nil, contract, sides); err != nil {
		t.Fatalf("live sides with an hour-old trade: %v", err)
	}
}

// Through the preview: a bounded-limit draft reads the bid/ask quote, and a
// draft with its own limit the ordinary one.
func TestOrderPreviewRoutesABoundedLimitDraftToTheBidAskQuote(t *testing.T) {
	t.Parallel()
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	plain := fixedPreviewQuote(2.4, 2.6)
	var trade, sides int
	srv.testSeams.orderPreviewQuote = func(ctx context.Context, c rpc.ContractParams, d time.Duration) (rpc.OrderQuoteSnapshot, error) {
		trade++
		return plain(ctx, c, d)
	}
	srv.testSeams.orderPreviewSidesQuoteForTest = func(ctx context.Context, c rpc.ContractParams, d time.Duration) (rpc.OrderQuoteSnapshot, error) {
		sides++
		return plain(ctx, c, d)
	}
	srv.testSeams.orderPreviewPositionImpact = fixedPreviewPosition(4, 2, rpc.OrderPositionEffectReduce)
	contract := rpc.ContractParams{ConID: 700001, Symbol: "SYNTH", SecType: "OPT", Currency: "EUR", Expiry: "20261218", Right: "C", Strike: 50, Multiplier: 100}
	_, _ = srv.previewOrder(t.Context(), rpc.OrderPreviewParams{Action: "sell", Quantity: 2, Contract: contract, Strategy: rpc.OrderStrategyBoundedLimit,
		Bounded: &rpc.OrderBoundedLimit{Concession: 0.5, WorstPrice: 1, MaxSpreadPctOfMid: 50}})
	if sides != 1 || trade != 0 {
		t.Fatalf("bounded-limit draft read %d bid/ask and %d last-trade quotes, want 1 and 0", sides, trade)
	}
	limit := 2.5
	_, _ = srv.previewOrder(t.Context(), rpc.OrderPreviewParams{Action: "sell", Quantity: 2, Contract: contract, LimitPrice: &limit})
	if sides != 1 || trade != 1 {
		t.Fatalf("explicit-limit draft read %d bid/ask and %d last-trade quotes, want 1 and 1 in all", sides, trade)
	}
}

// Under a broker authority the bid/ask read waits for both sides; the
// ordinary read does not.
func TestPreviewSidesQuoteWaitsForBothSides(t *testing.T) {
	t.Parallel()
	var asked []bool
	srv := &Server{
		testSeams: serverTestSeams{
			orderPreviewExactQuoteForTest: func(_ context.Context, _ rpc.ContractParams, _ time.Duration, requireBidAsk bool) (rpc.OrderQuoteSnapshot, error) {
				asked = append(asked, requireBidAsk)
				return rpc.OrderQuoteSnapshot{}, nil
			},
		},
	}
	contract := rpc.ContractParams{ConID: 700001, Symbol: "SYNTH", SecType: "OPT", Currency: "EUR"}
	authority := &orderPreviewBrokerAuthority{}
	_, _ = srv.fetchPreviewSidesQuote(t.Context(), contract, time.Second, authority)
	_, _ = srv.fetchPreviewQuoteBound(t.Context(), contract, time.Second, authority)
	if len(asked) != 2 || !asked[0] || asked[1] {
		t.Fatalf("exact reads asked for both sides %v, want [true false]", asked)
	}
}
