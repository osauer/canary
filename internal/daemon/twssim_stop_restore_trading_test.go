// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// Canary cancels or shrinks its own stops for a sale that cannot join their
// group, and the sale then fails: the stops come back, once, never looser and
// never beside a sale that may still work. SYNA trades at 50.00 with a
// two-cent spread and 100 are held; every figure is invented.

// twoStops places Canary's own trailing stops for 60 and 40 of the 100 SYNA
// held, each in its own group, so that a sale of the line can join neither.
// The stock then rises to 52, which takes both stops to 49.40 at the broker.
// The daemon has not read that when a scenario starts.
func (d *simDesk) twoStops() (rpc.OrderPlaceResult, rpc.OrderPlaceResult) {
	d.t.Helper()
	pct := 5.0
	place := func(qty int) rpc.OrderPlaceResult {
		stop := d.previewPlace(rpc.OrderPreviewParams{Action: "SELL", Contract: synaContract, Quantity: qty, OrderType: rpc.OrderTypeTRAIL, TIF: "GTC",
			Trail: &rpc.OrderTrailSpec{OffsetType: "percent", TrailingPercent: &pct, InitialStopPrice: 47.5}})
		d.waitStatus(stop.OrderRef, func(v rpc.OrderView) bool { return v.Open && v.SendState == orderbook.OrderSendStateBrokerAcknowledged })
		return stop
	}
	first, second := place(60), place(40)
	d.sim.MovePrice(900001, 52)
	return first, second
}

// saleToken reviews a limit sale of qty SYNA that rests above the market.
func (d *simDesk) saleToken(qty int) string {
	d.t.Helper()
	limit := 60.0
	preview, rerr := dispatchJSON[rpc.OrderPreviewResult](d.t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "SELL", Contract: synaContract,
		Quantity: qty, OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
	if rerr != nil || !preview.TokenMinted {
		d.t.Fatalf("sale preview: %+v minted=%t", rerr, preview.TokenMinted)
	}
	return preview.PreviewToken
}

// atTheSale runs hook just before the third send: two changes of Canary's own
// stops come first, then the sale.
func (d *simDesk) atTheSale(hook func()) {
	sends := 0
	d.srv.testSeams.orderWriteBeforeBrokerSend = func() {
		if sends++; sends == 3 {
			hook()
		}
	}
}

// failTheSale makes the sale's own send fail with err, and no other.
func (d *simDesk) failTheSale(err error) {
	d.atTheSale(func() {
		d.srv.testSeams.orderPlaceBroker = func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error {
			d.srv.testSeams.orderPlaceBroker = nil
			return err
		}
	})
}

// workingStops are the SYNA stops working at the broker.
func (d *simDesk) workingStops() (stops []twssim.Order, shares float64) {
	for _, o := range d.sim.Book().Orders() {
		if o.ConID == 900001 && o.Action == "SELL" && o.OrderType == rpc.OrderTypeTRAIL && o.Working() {
			stops = append(stops, o)
			shares += o.Quantity - o.Filled
		}
	}
	return stops, shares
}

// waitProtected waits until stops for shares SYNA work at the broker, each as
// tight as before and in a group of its own.
func (d *simDesk) waitProtected(shares float64) {
	d.t.Helper()
	d.waitFor("the stops back at the broker", 40*time.Second, func() bool { _, n := d.workingStops(); return n >= shares })
	stops, n := d.workingStops()
	if n != shares {
		d.t.Fatalf("stops for %g shares work, want %g: %+v", n, shares, stops)
	}
	groups := map[string]bool{}
	for _, o := range stops {
		if o.TrailStopPrice < 49.4-1e-9 || o.TrailingPercent != 5 || o.TIF != "GTC" || o.OcaGroup == "" || groups[o.OcaGroup] {
			d.t.Fatalf("a stop came back changed: %+v", o)
		}
		groups[o.OcaGroup] = true
	}
}

var errSaleUnsent = ibkrlib.WithSendDisposition(errors.New("synthetic: the gateway refused the frame"), ibkrlib.SendDispositionDefinitelyUnsent)

// The sale is refused before its first byte leaves.
func TestSimulatedTWSStopsComeBackAfterAnUnsentSale(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	d.twoStops()
	token := d.saleToken(100)
	d.failTheSale(errSaleUnsent)
	if _, rerr := d.place(token); rerr == nil {
		t.Fatal("the sale was accepted")
	} else {
		t.Logf("the reader is told: %s", rerr.Message)
	}
	d.waitProtected(100)
}

// syna is the reader's own view of the holding's protection.
func (d *simDesk) syna() rpc.ProtectionCoverageRow {
	d.t.Helper()
	pos, rerr := dispatchJSON[rpc.PositionsResult](d.t, d.srv, rpc.MethodPositionsList, rpc.PositionsListParams{})
	if rerr != nil || pos.ProtectionCoverage == nil {
		d.t.Fatalf("positions: %+v", rerr)
	}
	for _, row := range pos.ProtectionCoverage.ByUnderlying {
		if row.Underlying == "SYNA" {
			return row
		}
	}
	d.t.Fatalf("no protection row of SYNA: %+v", pos.ProtectionCoverage)
	return rpc.ProtectionCoverageRow{}
}

// saleOrder is the limit sale as the broker holds it.
func (d *simDesk) saleOrder() twssim.Order {
	d.t.Helper()
	var sale twssim.Order
	d.waitFor("the sale at the broker", 15*time.Second, func() bool {
		for _, o := range d.sim.Book().Orders() {
			if o.ConID == 900001 && o.OrderType == "LMT" {
				sale = o
			}
		}
		return sale.OrderID != 0
	})
	return sale
}

// passes lets the restore look n more times.
func (d *simDesk) passes(n int) {
	for range n {
		d.srv.runStopRestores(d.t.Context())
		time.Sleep(100 * time.Millisecond)
	}
}

// Of two stops the sale of 70 cancels one and shrinks the other; the shrunk
// one grows back as the same order.
func TestSimulatedTWSAShrunkStopGrowsBack(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	first, second := d.twoStops()
	token := d.saleToken(70)
	d.failTheSale(errSaleUnsent)
	if _, rerr := d.place(token); rerr == nil {
		t.Fatal("the sale was accepted")
	} else {
		t.Logf("the reader is told: %s", rerr.Message)
	}
	d.waitProtected(100)
	stops, _ := d.workingStops()
	kept := 0
	for _, o := range stops {
		if o.OrderRef == first.OrderRef || o.OrderRef == second.OrderRef {
			kept++
		}
	}
	if kept != 1 || len(stops) != 2 {
		t.Fatalf("one stop grows back as itself and one is new, got %+v", stops)
	}
}

// The stop for 60 is shrunk for a sale of 50 and cancelled for another of 60,
// and one record stands for both. Whichever of the two the broker rejects, in
// either order, the stops cover what is held in the end.
func TestSimulatedTWSAStopShrunkForTwoSalesComesBack(t *testing.T) {
	for _, tc := range []struct {
		name    string
		want    float64
		outcome func(d *simDesk, first, second int)
	}{
		{"the second rejected, then the first fills", 50, func(d *simDesk, first, second int) {
			d.must(d.sim.RejectWorking(second))
			d.passes(2)
			d.must(d.sim.Fill(first, 0, 60))
		}},
		{"the first fills, then the second rejected", 50, func(d *simDesk, first, second int) {
			d.must(d.sim.Fill(first, 0, 60))
			d.passes(2)
			d.must(d.sim.RejectWorking(second))
		}},
		{"both rejected", 100, func(d *simDesk, first, second int) {
			d.must(d.sim.RejectWorking(second))
			d.must(d.sim.RejectWorking(first))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := startSimDesk(t, twssim.Options{}, true)
			d.twoStops()
			sale := func(qty int) int {
				res, rerr := d.place(d.saleToken(qty))
				if rerr != nil {
					t.Fatalf("the sale of %d: %+v", qty, rerr)
				}
				d.waitStatus(res.OrderRef, func(v rpc.OrderView) bool { return v.SendState == orderbook.OrderSendStateBrokerAcknowledged })
				return res.ReservedOrderID
			}
			first := sale(50)
			second := sale(60)
			if _, n := d.workingStops(); n != 40 {
				t.Fatalf("the stops sell %g beside both sales, want 40", n)
			}
			tc.outcome(d, first, second)
			d.waitFor("the stop that belongs there", 40*time.Second, func() bool {
				d.passes(1)
				_, n := d.workingStops()
				return n == tc.want
			})
		})
	}
}

func (d *simDesk) must(err error) {
	d.t.Helper()
	if err != nil {
		d.t.Fatal(err)
	}
}

// The broker rejects the sale after both stops were cancelled for it.
func TestSimulatedTWSStopsComeBackAfterARejectedSale(t *testing.T) {
	for _, kind := range []string{twssim.FaultReject, twssim.FaultRejectAfterAck} {
		t.Run(kind, func(t *testing.T) {
			d := startSimDesk(t, twssim.Options{}, true)
			d.twoStops()
			token := d.saleToken(100)
			d.sim.ArmFault(twssim.Fault{Kind: kind})
			if _, rerr := d.place(token); rerr != nil {
				t.Logf("the reader is told: %s", rerr.Message)
			}
			d.waitProtected(100)
			d.passes(3)
			d.waitProtected(100)
		})
	}
}

// 30 of 100 are sold, then the broker rejects the rest: the 70 still held are
// covered, and no share twice.
func TestSimulatedTWSStopsComeBackForWhatIsStillHeld(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	d.twoStops()
	token := d.saleToken(100)
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultPartial, Quantity: 30})
	if _, rerr := d.place(token); rerr != nil {
		t.Fatalf("the sale: %+v", rerr)
	}
	sale := d.saleOrder()
	d.passes(3)
	if stops, _ := d.workingStops(); len(stops) != 0 {
		t.Fatalf("a stop came back beside the working sale: %+v", stops)
	}
	if err := d.sim.RejectWorking(sale.OrderID); err != nil {
		t.Fatal(err)
	}
	d.waitProtected(70)
	d.passes(3)
	d.waitProtected(70)
}

// Nobody can say whether the sale left. Nothing is placed beside it, however
// often Canary looks, and the reader is told on every surface.
func TestSimulatedTWSNoStopComesBackBesideAnUnclearSale(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	d.twoStops()
	token := d.saleToken(100)
	d.failTheSale(ibkrlib.WithSendDisposition(errors.New("synthetic: the connection ended during the write"), ibkrlib.SendDispositionMayHaveWritten))
	_, rerr := d.place(token)
	if rerr == nil {
		t.Fatal("the sale was accepted")
	}
	t.Logf("the reader is told: %s", rerr.Message)
	sent := len(d.realPlaces())
	d.passes(5)
	if stops, _ := d.workingStops(); len(stops) != 0 || len(d.realPlaces()) != sent {
		t.Fatalf("a stop was placed beside an unclear sale: %+v", stops)
	}
	row := d.syna()
	t.Logf("positions say: %s %v %s", row.State, row.WarningCodes, row.Message)
	if row.State != rpc.ProtectionCoverageStateUnprotected || !slices.Contains(row.WarningCodes, "stop_not_restored") ||
		!strings.Contains(row.Message, "may have reached the broker") || !strings.Contains(rerr.Message, "are unprotected") {
		t.Fatalf("the gap is not told: %+v / %s", row, rerr.Message)
	}
}

// The broker takes the sale and says nothing. Its open orders show it working;
// the stops come back only once it is rejected.
func TestSimulatedTWSASilentSaleHoldsTheStops(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	d.twoStops()
	token := d.saleToken(100)
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultSilent})
	if _, rerr := d.place(token); rerr != nil {
		t.Logf("the reader is told: %s", rerr.Message)
	}
	sale := d.saleOrder()
	d.passes(4)
	if stops, _ := d.workingStops(); len(stops) != 0 {
		t.Fatalf("a stop came back beside the sale: %+v", stops)
	}
	if err := d.sim.RejectWorking(sale.OrderID); err != nil {
		t.Fatal(err)
	}
	d.waitProtected(100)
}

// crashAt ends the daemon at its nth send as a crash does: nothing after that
// point runs, and nothing is recorded any more. The daemon that starts next
// finds what the journal and the store held then.
func (d *stopDesk) crashAt(n int, token string) {
	d.t.Helper()
	sends, stopped := 0, make(chan (<-chan struct{}), 1)
	d.srv.testSeams.orderWriteBeforeBrokerSend = func() {
		if sends++; sends == n {
			stopped <- d.beginStop()
			runtime.Goexit()
		}
	}
	go d.srv.placeOrder(context.Background(), rpc.OrderPlaceParams{PreviewToken: token, Origin: rpc.OrderOriginAgent}) //nolint:errcheck // it never returns
	<-<-stopped
	d.start(d.t, d.sim)
}

// The daemon stops after the first stop was cancelled for the sale and before
// the second was. The sale was never staged, which the next daemon proves:
// the first stop comes back, once, over another restart too. Of the second
// nobody can say whether its cancel left, so it is neither repeated nor
// doubled, and the reader is told.
func TestSimulatedTWSAStopComesBackAfterARestart(t *testing.T) {
	d := startStopDesk(t)
	d.twoStops()
	d.crashAt(2, d.saleToken(100))
	// The second stop still works at the broker.
	d.waitProtected(100)
	for range 2 {
		d.stop()
		d.start(t, d.sim)
		d.waitStatus(func() string { stops, _ := d.workingStops(); return stops[0].OrderRef }(), func(v rpc.OrderView) bool { return v.Open })
		d.passes(3)
		d.waitProtected(100)
	}
	doc, _, err := d.srv.stopRestores(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range doc.Restores {
		t.Logf("%s: %s %s", r.Stop.OrderRef, r.State, r.Report)
	}
	for _, o := range d.sim.Book().Orders() {
		if o.OrderType == "LMT" {
			t.Fatalf("the unsent sale reached the broker: %+v", o)
		}
	}
}

// The daemon stops while the sale itself is on its way: the journal holds the
// attempt and no outcome. The next daemon places nothing and says so.
func TestSimulatedTWSNoStopComesBackAfterARestartAtTheSale(t *testing.T) {
	d := startStopDesk(t)
	d.twoStops()
	d.crashAt(3, d.saleToken(100))
	d.waitFor("the reader told of the gap", 40*time.Second, func() bool {
		return strings.Contains(d.syna().Message, "may have reached the broker")
	})
	t.Logf("positions say: %s", d.syna().Message)
	d.passes(3)
	if stops, _ := d.workingStops(); len(stops) != 0 {
		t.Fatalf("a stop was placed beside an unclear sale: %+v", stops)
	}
}

// The freeze goes on while the sale fails: the stops wait for it to lift, the
// reader is told meanwhile, and then they come back.
func TestSimulatedTWSStopsWaitForTheFreeze(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	d.twoStops()
	token := d.saleToken(100)
	d.atTheSale(func() { d.planFreeze(true) })
	_, rerr := d.place(token)
	if rerr == nil {
		t.Fatal("the sale was accepted")
	}
	t.Logf("the reader is told: %s", rerr.Message)
	d.passes(3)
	if stops, _ := d.workingStops(); len(stops) != 0 {
		t.Fatalf("a stop was placed under the freeze: %+v", stops)
	}
	if row := d.syna(); !strings.Contains(row.Message, "frozen") || !slices.Contains(row.WarningCodes, "stop_not_restored") {
		t.Fatalf("the gap under the freeze is not told: %+v", row)
	} else {
		t.Logf("positions say: %s", row.Message)
	}
	d.planFreeze(false)
	d.waitProtected(100)
}

// The price falls through the stops while they are away. A stop at its old
// level would sell at once and one further down would be looser, so neither
// is placed and the reader is told.
func TestSimulatedTWSNoStopComesBackThroughTheMarket(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	d.twoStops()
	token := d.saleToken(100)
	sent := len(d.realPlaces())
	d.failTheSale(errSaleUnsent)
	inner := d.srv.testSeams.orderWriteBeforeBrokerSend
	sends := 0
	d.srv.testSeams.orderWriteBeforeBrokerSend = func() {
		if sends++; sends == 3 {
			d.sim.MovePrice(900001, 48)
			time.Sleep(time.Second)
		}
		inner()
	}
	_, rerr := d.place(token)
	if rerr == nil {
		t.Fatal("the sale was accepted")
	}
	t.Logf("the reader is told: %s", rerr.Message)
	d.passes(3)
	for _, o := range d.sim.Book().Orders() {
		if o.Filled > 0 {
			t.Errorf("something was sold: %+v", o)
		}
	}
	if len(d.realPlaces()) != sent {
		t.Errorf("a stop left Canary: %d orders before the sale, %d now", sent, len(d.realPlaces()))
	}
	if stops, _ := d.workingStops(); len(stops) != 0 || !strings.Contains(rerr.Message, "60 shares of SYNA are unprotected") || !strings.Contains(rerr.Message, " at 49.40 for the sale ") ||
		!strings.Contains(rerr.Message, "the price is already at or below the stop (47.99 now), so the stop would sell at once") {
		t.Fatalf("stops %+v, told %s", stops, rerr.Message)
	}
	t.Logf("positions say: %s", d.syna().Message)
}
