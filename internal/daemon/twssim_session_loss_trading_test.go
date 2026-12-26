// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// A broker session that ends while a review waits for its quote refuses the
// review at once and names the cause; it does not sit out the quote's budget
// and blame the quote.
func TestSimulatedTWSSessionLostDuringAQuote(t *testing.T) {
	setSessions(t, true)
	d := startSimDesk(t, twssim.Options{}, true)
	if err := d.sim.SetFeed(900001, twssim.FeedNone); err != nil {
		t.Fatal(err)
	}
	asked := func() int {
		n := 0
		for _, f := range d.sim.Recorder().Frames() {
			if f.Name == "reqMktData" && slices.Contains(f.Fields, "900001") {
				n++
			}
		}
		return n
	}
	before := asked()
	type answer struct {
		res  rpc.OrderPreviewResult
		rerr *rpc.Error
	}
	done := make(chan answer, 1)
	limit := 49.0
	go func() {
		res, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "SELL",
			Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Currency: "USD", Exchange: "SMART"}, Quantity: 10, OrderType: "LMT", LimitPrice: &limit,
			Strategy: "explicit-limit", TIF: "DAY", TimeoutMs: 30_000})
		done <- answer{res, rerr}
	}()
	d.waitFor("the review's quote request", 20*time.Second, func() bool { return asked() > before })
	d.sim.DropSessions()
	dropped := time.Now()
	got := <-done
	if got.rerr == nil || got.rerr.Reason != previewBrokerSessionChangedCode || got.res.TokenMinted {
		t.Fatalf("review over a lost session: %+v, minted %t; want %s", got.rerr, got.res.TokenMinted, previewBrokerSessionChangedCode)
	}
	if waited := time.Since(dropped); waited > 5*time.Second {
		t.Fatalf("the refusal took %s of a 30s budget", waited)
	}
}
