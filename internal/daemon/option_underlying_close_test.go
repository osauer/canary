// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/rpc"
)

// An option-only underlying can supply close context when no model spot is
// present. The test proves that data path, not recovery of broker model ticks.
func TestOptionOnlyUnderlyingGetsItsClose(t *testing.T) {
	s := &Server{
		marketCaches: marketCacheRuntime{
			prevCloses: quotes.NewPrevCloseCache(),
		},
	}
	asked := map[string]int{}
	s.testSeams.optionUnderlyingCloseForTest = func(_ context.Context, c rpc.ContractParams) (float64, bool) {
		asked[c.Symbol]++
		if c.SecType != "STK" || c.Exchange != "SMART" || c.Currency != "USD" {
			t.Errorf("underlying contract = %+v, want a SMART USD stock", c)
		}
		return 7.5, true
	}
	stocks := []rpc.PositionView{mandateReductionStock("SYNA", 9101, 100, 50)}
	stocks[0].Currency = "USD"
	call := rpc.PositionView{Symbol: "SYNO", SecType: rpc.SecTypeOption, ConID: 9201, Exchange: "SMART", Currency: "USD",
		Quantity: 8, Multiplier: 100, Mark: 0.4, Expiry: "20261120", Strike: 8, Right: "C", DataType: rpc.MarketDataLive}
	held := rpc.PositionView{Symbol: "SYNA", SecType: rpc.SecTypeOption, ConID: 9202, Exchange: "SMART", Currency: "USD",
		Quantity: 1, Multiplier: 100, Mark: 2, Expiry: "20261120", Strike: 55, Right: "C", DataType: rpc.MarketDataLive}
	options := []rpc.PositionView{call, call, held}
	options[1].ConID = 9203

	s.prewarmOptionUnderlyingCloses(t.Context(), nil, stocks, options)
	s.fillOptionUnderlyingPrevClose(options)

	if asked["SYNO"] != 1 || asked["SYNA"] != 0 {
		t.Fatalf("asked %v, want the option-only name once and the held stock left to its own prewarm", asked)
	}
	if options[0].PrevClose == nil || *options[0].PrevClose != 7.5 || options[1].PrevClose == nil {
		t.Fatalf("option rows carry no underlying close: %+v", options[0].PrevClose)
	}
	legs, _, _, reasons := mandatebook.Legs(&rpc.PositionsResult{Stocks: stocks, Options: options[:1]}, "USD", mandateTestNow)
	if len(reasons) > 0 {
		t.Fatal(reasons)
	}
	for _, l := range legs {
		if l.Symbol != "SYNA" && !(l.Spot == 7.5 && l.IV != nil) {
			t.Fatalf("option leg = %+v, want priced at the underlying close with a mark-implied volatility", l)
		}
	}
}
