// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// A waiting order the broker reports again and again adds nothing to its record
// and stays open; its cancellation is recorded at once.
func TestSimulatedTWSUnchangedAnswersAddNothing(t *testing.T) {
	clearSimulationAtEnd(t)
	now := time.Now()
	marketcal.SimulateSession(marketcal.MarketUSEquity, marketcal.Window{Open: now.Add(-time.Hour), Close: now.Add(6 * time.Hour)})
	d := startSimDesk(t, twssim.Options{}, true)
	limit := 20.0
	preview, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "BUY",
		Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Quantity: 1,
		OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
	if rerr != nil || !preview.TokenMinted {
		t.Fatalf("preview: %+v", rerr)
	}
	placed, rerr := d.place(preview.PreviewToken)
	if rerr != nil || !placed.Accepted {
		t.Fatalf("place: %+v", rerr)
	}
	stored := func() int {
		t.Helper()
		events, err := d.srv.orders.orderJournal.LoadEvents(0)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, ev := range events {
			if ev.OrderRef == placed.OrderRef {
				n++
			}
		}
		return n
	}
	churn := func(times int) {
		t.Helper()
		c := d.srv.gatewayConnectorForTest()
		before := c.ReaderLoad().Frames
		frames := d.sim.Churn(times)
		if frames == 0 {
			t.Fatal("the broker had no working order to report")
		}
		d.waitFor("the answers to be read", 30*time.Second, func() bool {
			load := c.ReaderLoad()
			return load.Running == 0 && load.Frames >= before+frames
		})
	}
	open := func(v rpc.OrderView) bool { return v.Open && v.Status == "Submitted" }
	d.waitStatus(placed.OrderRef, open)
	// The first complete answer after the placement may still be new.
	churn(2)
	before := stored()
	churn(20)
	if after := stored(); after != before {
		t.Errorf("20 unchanged answers added %d events", after-before)
	}
	d.waitStatus(placed.OrderRef, open)

	if _, rerr := dispatchJSON[rpc.OrderCancelResult](t, d.srv, rpc.MethodOrderCancel, rpc.OrderCancelParams{ID: placed.OrderRef, Origin: rpc.OrderOriginAgent}); rerr != nil {
		t.Fatalf("cancel: %+v", rerr)
	}
	d.waitStatus(placed.OrderRef, func(v rpc.OrderView) bool { return !v.Open })
	if after := stored(); after <= before {
		t.Error("the cancellation was not recorded")
	}
}
