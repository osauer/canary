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
	// The review looks its contract up and then asks for the quote. The
	// daemon's other readers quote SYNA too, so a quote alone does not say
	// that the review has come this far.
	before := len(d.sim.Recorder().Frames())
	quoting := func() bool {
		lookedUp := false
		for _, f := range d.sim.Recorder().Frames()[before:] {
			switch {
			case f.Name == "reqContractDetails" && slices.Contains(f.Fields, "SYNA"):
				lookedUp = true
			case f.Name == "reqMktData" && lookedUp && slices.Contains(f.Fields, "900001"):
				return true
			}
		}
		return false
	}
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
	d.waitFor("the review's quote request", 20*time.Second, quoting)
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

// tokenSession names the broker session current now, empty without one.
func (d *simDesk) tokenSession() string {
	authority, err := d.srv.captureOrderPreviewBrokerAuthority()
	if err != nil {
		return ""
	}
	return authority.tokenSession()
}

// A preview is good on the connection it was reviewed on and on no other,
// however alike the two look: the account, the holdings and the count of
// portfolio changes can all be the same after a reconnect.
func TestSimulatedTWSPreviewFromBeforeAReconnectIsRefused(t *testing.T) {
	setSessions(t, true)
	d := startSimDesk(t, twssim.Options{}, true)
	limit := 53.0
	preview := func() rpc.OrderPreviewResult {
		t.Helper()
		var res rpc.OrderPreviewResult
		var rerr *rpc.Error
		d.waitFor("a preview", 30*time.Second, func() bool {
			res, rerr = dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "SELL",
				Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Currency: "USD", Exchange: "SMART"}, Quantity: 10, OrderType: "LMT", LimitPrice: &limit,
				Strategy: "explicit-limit", TIF: "DAY"})
			return rerr == nil && res.TokenMinted
		})
		return res
	}
	for round := range 3 {
		before, session := preview(), d.tokenSession()
		d.sim.DropSessions()
		d.waitFor("the new session", 30*time.Second, func() bool {
			now := d.tokenSession()
			return now != "" && now != session
		})
		after := preview() // the daemon can trade again, so only the old token's session is wrong
		placed, rerr := d.place(before.PreviewToken)
		if rerr == nil || rerr.Reason != previewBrokerSessionChangedCode || placed.Accepted {
			t.Fatalf("round %d: a preview from before the reconnect: %+v, accepted %t; want %s", round, rerr, placed.Accepted, previewBrokerSessionChangedCode)
		}
		if n := len(d.realPlaces()); n != round {
			t.Fatalf("round %d: %d orders at the broker", round, n)
		}
		if placed, rerr := d.place(after.PreviewToken); rerr != nil || !placed.Accepted {
			t.Fatalf("round %d: the preview made after the reconnect: %+v", round, rerr)
		}
	}
}
