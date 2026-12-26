// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"errors"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The positions carry no option bid, so the opportunity engine reads one
// itself: an exact quote of each option whose exercise could pay, and of no
// other. Without a quote no exercise is listed.
func TestOpportunitiesReadTheQuoteOfAnExercise(t *testing.T) {
	now := time.Date(2026, 6, 12, 15, 0, 0, 0, time.UTC)
	stock := rpc.PositionView{Symbol: "SYNTHB", SecType: "STK", ConID: 1, Currency: "USD", Quantity: 200, Bid: new(79.9), Ask: new(80.0), PriceAt: now}
	option := func(conID int, right string, strike, qty float64) rpc.PositionView {
		return rpc.PositionView{Symbol: "SYNTHB", SecType: "OPT", ConID: conID, Currency: "USD", Quantity: qty, Right: right, Strike: strike, Expiry: "20260619", Multiplier: 100}
	}
	quote := rpc.OrderQuoteSnapshot{Bid: new(19.5), Ask: new(19.7), DataType: rpc.MarketDataLive, PriceAt: now, AsOf: now}
	for name, tc := range map[string]struct {
		at          time.Time
		options     []rpc.PositionView
		quoteErr    error
		reads, want int
	}{
		"a put worth exercising":     {at: now, options: []rpc.PositionView{option(2, "P", 100, 2)}, reads: 1, want: 1},
		"out of the money and short": {at: now, options: []rpc.PositionView{option(2, "P", 60, 2), option(3, "C", 100, 2), option(4, "P", 100, -2)}},
		"no quote":                   {at: now, options: []rpc.PositionView{option(2, "P", 100, 2)}, quoteErr: errors.New("synthetic"), reads: 1},
		"options closed":             {at: now.Add(12 * time.Hour), options: []rpc.PositionView{option(2, "P", 100, 2)}},
	} {
		t.Run(name, func(t *testing.T) {
			f := &optionEvidenceFixture{prices: map[int]rpc.OrderQuoteSnapshot{2: quote, 3: quote, 4: quote}, quoteErr: tc.quoteErr}
			srv := &Server{}
			srv.engines.tradeProposals = &proposalEngine{server: srv, optionExitSource: f, now: func() time.Time { return tc.at }}
			e := &opportunityEngine{server: srv}
			held := &rpc.PositionsResult{Stocks: []rpc.PositionView{stock}, Options: tc.options}
			pos := e.withExerciseQuotes(t.Context(), policyfiles.DefaultOpportunity(), rpc.OpportunityPolicyStatus{}, held, tc.at)
			opps := e.generate(policyfiles.DefaultOpportunity(), rpc.OpportunityPolicyStatus{}, pos, rpc.OpportunitySourceFingerprints{}, stateio.BrokerScope{}, tc.at)
			if f.reads != tc.reads || len(opps) != tc.want {
				t.Fatalf("%d quotes read, %d exercises listed, want %d and %d", f.reads, len(opps), tc.reads, tc.want)
			}
			if tc.want == 1 && (len(opps[0].Blockers) != 0 || opps[0].OptionBid == nil || *opps[0].OptionBid != 19.5) {
				t.Fatalf("listed exercise: %+v", opps[0])
			}
			if held.Options[0].OptionBid != nil {
				t.Fatal("the quote was written into the shared positions")
			}
		})
	}
}
