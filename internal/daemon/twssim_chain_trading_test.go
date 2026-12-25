// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"slices"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/gammastore"
	"github.com/osauer/canary/v5/internal/daemon/optionchain"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A live chain read through the real daemon and wire client: a window
// centred away from the money, every leg with its quote, model IV, the four
// Greeks, open interest and contract id, and the expiry and trading class in
// the form an option order takes them back.
func TestSimulatedTWSLiveChainRead(t *testing.T) {
	d, exps := optionDesk(t, nil, true)
	expiry := gammastore.DisplayExpiry(exps[2])
	res, rerr := dispatchJSON[rpc.ChainResult](t, d.srv, rpc.MethodChainFetch, rpc.ChainFetchParams{Symbol: "SYNA", Expiry: expiry, Width: 1, Side: "both", CenterStrike: 56})
	if rerr != nil {
		t.Fatalf("chain.fetch: %+v\n%s", rerr, tail(d.log.String(), 4000))
	}
	if res.Symbol != "SYNA" || res.Expiry != expiry || res.TradingClass != "SYNA" {
		t.Fatalf("identity %q %q %q", res.Symbol, res.Expiry, res.TradingClass)
	}
	want := []float64{50, 55, 60}
	if len(res.Strikes) != len(want) {
		t.Fatalf("strikes %+v", res.Strikes)
	}
	for i, row := range res.Strikes {
		if row.Strike != want[i] || row.IsATM != (row.Strike == 50) {
			t.Fatalf("row %d: strike %v atm %v", i, row.Strike, row.IsATM)
		}
		for _, right := range []string{"C", "P"} {
			values, oi, conID := []*float64{row.CallBid, row.CallAsk, row.CallIV, row.CallDelta, row.CallGamma, row.CallTheta, row.CallVega}, row.CallOI, row.CallConID
			if right == "P" {
				values, oi, conID = []*float64{row.PutBid, row.PutAsk, row.PutIV, row.PutDelta, row.PutGamma, row.PutTheta, row.PutVega}, row.PutOI, row.PutConID
			}
			id, _ := d.sim.Book().OptionConIDFor(900001, exps[2], row.Strike, right)
			if slices.Contains(values, nil) || oi == nil {
				t.Fatalf("%v%s incomplete: %+v", row.Strike, right, row)
			}
			if conID != id || id == 0 {
				t.Fatalf("%v%s con id %d, listed %d", row.Strike, right, conID, id)
			}
		}
	}
	if res.TradableSummary == nil || res.TradableSummary.LiveBidAskLegs != 6 {
		t.Fatalf("summary %+v", res.TradableSummary)
	}
	// After a full bulk prewarm of the expiry, a second read with an unlisted
	// strike in its initial candidate window recognises the expiry as already
	// prewarmed without triggering another bulk contract lookup (even on a
	// cancelled context that would fail any broker request).
	c := d.srv.gatewayConnector()
	if !c.IsOptionChainPrewarmed("SYNA", "SYNA", exps[2]) {
		t.Fatalf("expiry %s not marked prewarmed after chain.fetch", exps[2])
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if !optionchain.Prewarm(cancelled, c, "SYNA", "SYNA", exps[2], []rpc.ChainStrike{{Strike: 52.5}}, true, true) {
		t.Fatal("prewarmChainContracts did not short-circuit for an already-prewarmed expiry")
	}
}
