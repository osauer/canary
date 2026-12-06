//go:build trading

package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v3/internal/marketcal"
	"github.com/osauer/canary/v3/internal/rpc"
	"github.com/osauer/canary/v3/pkg/ibkr/twssim"
)

// N1. An order marked to work outside regular hours, driven through the real
// preview and place path against the simulated broker. At night it is
// refused before any frame is sent; a preview taken in after-hours cannot be
// placed once the night session has begun; in the pre-market it is sent as a
// DAY limit carrying the mark, and stays the owner's to cancel.
func TestSimulatedTWSOutsideHoursOrderNeverWorksAtNight(t *testing.T) {
	t.Cleanup(marketcal.ClearSimulatedSessions)
	now := time.Now()
	marketcal.SimulateSession(marketcal.MarketUSEquity, marketcal.Window{Open: now.Add(-time.Hour), Close: now.Add(6 * time.Hour)})
	d := startSimDesk(t, twssim.Options{}, true)
	limit := 50.10
	marked := func() (rpc.OrderPreviewResult, *rpc.Error) {
		return dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "BUY",
			Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Quantity: 10,
			OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY", OutsideRTH: true})
	}
	refusedForTheNight := func(what string, rerr *rpc.Error) {
		t.Helper()
		if rerr == nil || !strings.Contains(rerr.Message, "would work in the night session") {
			t.Fatalf("%s: %+v, want the outside-hours refusal", what, rerr)
		}
		if strings.Contains(rerr.Message, "requires an open market session") || strings.Contains(rerr.Message, "regular session is closed") {
			t.Fatalf("%s reads as a closed-session refusal: %s", what, rerr.Message)
		}
	}

	// Night: refused at preview, nothing sent, not even a WhatIf.
	marketcal.SimulateSessionPhase(string(marketcal.PhaseOvernight))
	_, rerr := marked()
	refusedForTheNight("night preview", rerr)
	if frames := d.allPlaces(); len(frames) != 0 {
		t.Fatalf("a refused night preview sent %d order frames", len(frames))
	}

	// After-hours: the preview stands. The night begins before it is placed.
	marketcal.SimulateSessionPhase(string(marketcal.PhasePostMarket))
	preview, rerr := marked()
	if rerr != nil || preview.PreviewToken == "" {
		t.Fatalf("after-hours preview: %+v", rerr)
	}
	marketcal.SimulateSessionPhase(string(marketcal.PhaseOvernight))
	_, rerr = d.place(preview.PreviewToken)
	refusedForTheNight("placing an after-hours preview at night", rerr)
	if sent := d.realPlaces(); len(sent) != 0 {
		t.Fatalf("an order was transmitted at night: %+v", sent)
	}

	// Pre-market: sent once, as a DAY limit with the mark.
	marketcal.SimulateSessionPhase(string(marketcal.PhasePreMarket))
	preview, rerr = marked()
	if rerr != nil {
		t.Fatalf("pre-market preview: %+v", rerr)
	}
	placed, rerr := d.place(preview.PreviewToken)
	if rerr != nil || !placed.Accepted {
		t.Fatalf("pre-market place: %+v", rerr)
	}
	sent := d.realPlaces()
	if len(sent) != 1 || !sent[0].OutsideRTH || sent[0].TIF != "DAY" || sent[0].OrderType != "LMT" {
		t.Fatalf("pre-market frames: %+v", sent)
	}
	d.waitStatus(placed.OrderRef, func(v rpc.OrderView) bool {
		return v.OutsideRTH && v.LifecycleStatus != rpc.OrderLifecycleExpiredInferred
	})
}
