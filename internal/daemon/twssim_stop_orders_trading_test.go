// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// stopDesk is a daemon a scenario stops and starts again on one state
// database, with a clock it can move ahead of the wall clock.
type stopDesk struct {
	*simDesk
	stop func()
	db   string
	skew *atomic.Int64
}

func startStopDesk(t *testing.T) *stopDesk {
	t.Helper()
	return startStopDeskPolicies(t, twssim.Options{}, nil)
}

// startStopDeskPolicies is startStopDesk on opts, with the policy files in dir
// changed by edit before the first start.
func startStopDeskPolicies(t *testing.T, opts twssim.Options, edit func(dir string)) *stopDesk {
	t.Helper()
	requireSimTier(t)
	sim := startSim(t, opts)
	dir := shortTempDir(t)
	for key, sub := range map[string]string{"XDG_STATE_HOME": "state", "XDG_CONFIG_HOME": "config", "XDG_CACHE_HOME": "cache", "XDG_DATA_HOME": "data", "HOME": "home"} {
		t.Setenv(key, filepath.Join(dir, sub))
	}
	if err := WriteSimulatorPolicies(config.PolicyDir(), sim.Book().Base()); err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(config.PolicyDir())
	}
	d := &stopDesk{db: filepath.Join(dir, "daemon.db"), skew: &atomic.Int64{}}
	d.start(t, sim)
	return d
}

func (d *stopDesk) start(t *testing.T, sim *twssim.Server) {
	d.simDesk, d.stop = startExitPlanDaemon(t, sim, d.db, func(s *Server) {
		s.now = func() time.Time { return time.Now().Add(time.Duration(d.skew.Load())) }
	})
}

// beginStop starts the daemon's stop and returns once it has ended the work
// the daemon owns. The channel closes when the daemon has stopped.
func (d *stopDesk) beginStop() <-chan struct{} {
	done := make(chan struct{})
	go func() { d.stop(); close(done) }()
	begun := func() bool {
		d.srv.background.mu.Lock()
		defer d.srv.background.mu.Unlock()
		return d.srv.background.stopped
	}
	for deadline := time.Now().Add(10 * time.Second); !begun() && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	return done
}

// refuseTheStop makes the broker refuse the next attached stop and hold its
// entry untransmitted.
func (d *stopDesk) refuseTheStop() {
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultRejectChild, Code: 201, Message: "child order not supported"})
}

// atTheCancel runs hook in the withdrawal's write, just before its frame.
func (d *stopDesk) atTheCancel(hook func()) {
	sends := 0
	d.srv.testSeams.orderWriteBeforeBrokerSend = func() {
		if sends++; sends == 2 {
			hook()
		}
	}
}

// cancelUnsent makes the withdrawal's first cancel fail before any byte
// leaves, and places the pair. It returns once the record holds the failure.
func (d *stopDesk) cancelUnsent() rpc.OrderPlaceResult {
	d.t.Helper()
	d.refuseTheStop()
	sends := 0
	d.srv.testSeams.orderWriteBeforeBrokerSend = func() {
		sends++
		d.srv.testSeams.orderCancelBroker = nil
		if sends == 2 {
			d.srv.testSeams.orderCancelBroker = func(context.Context, int) error {
				return ibkrlib.WithSendDisposition(errors.New("synthetic: the socket is closed"), ibkrlib.SendDispositionDefinitelyUnsent)
			}
		}
	}
	placed := d.placeProtected(protectedAdd)
	d.waitFor("the failed cancel in the record", 15*time.Second, func() bool { return d.journaled(placed.OrderRef, orderbook.OrderJournalEventSendError) == 1 })
	return placed
}

func (d *stopDesk) journaled(ref, event string) int {
	n := 0
	for _, ev := range d.status(ref).Events {
		if ev.Type == event {
			n++
		}
	}
	return n
}

// The broker refuses an entry's stop as the daemon is stopped. The stop
// waits until the cancel of the entry has left, whether it was about to be
// sent or still waited for another order write.
func TestSimulatedTWSStopFinishesTheWithdrawal(t *testing.T) {
	for _, at := range []string{"the send", "the write lock"} {
		t.Run(at, func(t *testing.T) {
			d := startStopDesk(t)
			d.refuseTheStop()
			var placed rpc.OrderPlaceResult
			if at == "the send" {
				stopped := make(chan (<-chan struct{}), 1)
				d.atTheCancel(func() { stopped <- d.beginStop() })
				placed = d.placeProtected(protectedAdd)
				<-<-stopped
			} else {
				// The pair is sent under the write lock; the withdrawal waits
				// for it while the stop begins.
				preview, rerr := d.preview(protectedAdd)
				if rerr != nil {
					t.Fatalf("add.preview: %+v", rerr)
				}
				d.srv.brokerWrites.brokerWriteMu.Lock()
				var err error
				res, err := d.srv.placeOrder(t.Context(), rpc.OrderPlaceParams{PreviewToken: preview.PreviewToken, AcceptAddWarnings: true, Origin: rpc.OrderOriginAgent})
				if err != nil {
					d.srv.brokerWrites.brokerWriteMu.Unlock()
					t.Fatalf("order.place: %v", err)
				}
				placed = *res
				d.waitStatus(placed.AttachedStopOrderRef, func(v rpc.OrderView) bool { return !v.Open })
				time.Sleep(200 * time.Millisecond)
				stopped := d.beginStop()
				d.srv.brokerWrites.brokerWriteMu.Unlock()
				<-stopped
			}
			d.start(t, d.sim)
			if b := brokerOrder(t, d.sim, placed.ReservedOrderID); b.Status != "Cancelled" || d.cancels() != 1 {
				t.Fatalf("%d cancels reached the broker, which holds the entry %q: %s", d.cancels(), b.Status, orderLine(d.status(placed.OrderRef).Order))
			}
		})
	}
}

// A stop ends although another order write never gives the write lock back.
// The withdrawal then records no cancel, since none was sent.
func TestSimulatedTWSStopDoesNotWaitForeverForTheWithdrawal(t *testing.T) {
	d := startStopDesk(t)
	d.refuseTheStop()
	preview, rerr := d.preview(protectedAdd)
	if rerr != nil {
		t.Fatalf("add.preview: %+v", rerr)
	}
	d.srv.brokerWrites.brokerWriteMu.Lock()
	placed, err := d.srv.placeOrder(t.Context(), rpc.OrderPlaceParams{PreviewToken: preview.PreviewToken, AcceptAddWarnings: true, Origin: rpc.OrderOriginAgent})
	if err != nil {
		d.srv.brokerWrites.brokerWriteMu.Unlock()
		t.Fatalf("order.place: %v", err)
	}
	d.waitStatus(placed.AttachedStopOrderRef, func(v rpc.OrderView) bool { return !v.Open })
	began := time.Now()
	select {
	case <-d.beginStop():
	case <-time.After(8 * time.Second):
		d.srv.brokerWrites.brokerWriteMu.Unlock()
		t.Fatal("the stop still waits for the withdrawal")
	}
	d.srv.brokerWrites.brokerWriteMu.Unlock()
	t.Logf("stopped after %s", time.Since(began).Round(10*time.Millisecond))
	d.start(t, d.sim)
	v := d.status(placed.OrderRef).Order
	if d.cancels() != 0 || d.journaled(placed.OrderRef, orderbook.OrderJournalEventCancelRequested) != 0 || !v.Open || !strings.Contains(v.LastMessage, "has not been withdrawn") {
		t.Fatalf("%d cancels sent: %s", d.cancels(), orderLine(v))
	}
}

// A cancel that failed before any byte left does not count as sent: the
// daemon that placed the entry sends it again, once.
func TestSimulatedTWSUnsentWithdrawalIsSentAgain(t *testing.T) {
	d := startStopDesk(t)
	placed := d.cancelUnsent()
	v := d.status(placed.OrderRef).Order
	if d.cancels() != 0 || !v.Open || !strings.Contains(v.LastMessage, "has not been withdrawn") {
		t.Fatalf("after the failed cancel: %d sent, %s", d.cancels(), orderLine(v))
	}
	d.srv.withdrawUnprotectedEntries(t.Context())
	d.srv.withdrawUnprotectedEntries(t.Context())
	d.waitFor("the broker's cancel", 15*time.Second, func() bool { return brokerOrder(t, d.sim, placed.ReservedOrderID).Status == "Cancelled" })
	if n := d.cancels(); n != 1 {
		t.Fatalf("%d cancels, want one", n)
	}
}

// After a restart nothing can withdraw the entry: the broker reports no
// untransmitted order, so the new process cannot prove the order ID is the
// entry's. The record then says so and stays open; the sweep, which sees the
// same silence, does not close it as withdrawn or as never accepted.
func TestSimulatedTWSUnsentWithdrawalIsNeverCalledWithdrawn(t *testing.T) {
	d := startStopDesk(t)
	placed := d.cancelUnsent()
	d.stop()
	d.start(t, d.sim)
	d.sweepPastGrace(d.skew)
	for range 2 {
		d.srv.withdrawUnprotectedEntries(t.Context())
	}
	parent, stop := d.status(placed.OrderRef).Order, d.status(placed.AttachedStopOrderRef).Order
	want := "the entry has not been withdrawn and may still stand in TWS, untransmitted and without its stop"
	if !parent.Open || !strings.Contains(parent.LastMessage, want) || !strings.Contains(stop.LastMessage, want) {
		t.Fatalf("after the restart and the sweep:\nparent %s\nstop %s", orderLine(parent), orderLine(stop))
	}
	if b := brokerOrder(t, d.sim, placed.ReservedOrderID); b.Status != "Untransmitted" || d.cancels() != 0 {
		t.Fatalf("%d cancels, the broker holds the entry %q", d.cancels(), b.Status)
	}
	// Each reason is said once. A pass that runs before the restarted daemon has
	// its session has a reason of its own.
	reasons := map[string]int{}
	for line := range strings.Lines(d.log.String()) {
		if _, reason, ok := strings.Cut(line, "protected add: withdraw entry"); ok {
			reasons[reason]++
		}
	}
	said := false
	for reason, n := range reasons {
		said = said || strings.Contains(reason, "has not reported order ID")
		if n != 1 {
			t.Fatalf("one refusal is logged %d times, want once: %s", n, reason)
		}
	}
	if !said {
		t.Fatalf("the refused withdrawal is not logged:\n%s", d.log.String())
	}
}

// An order is on its way to the broker as the daemon is stopped. The stop
// waits until its outcome is recorded: the order fills while the daemon is
// down, and the next daemon knows it was sent.
func TestSimulatedTWSStopWaitsForAnOrderRequest(t *testing.T) {
	d := startStopDesk(t)
	preview, rerr := d.preview(synaAdd)
	if rerr != nil {
		t.Fatalf("add.preview: %+v", rerr)
	}
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultSilent})
	srv := d.srv
	stopped := make(chan (<-chan struct{}), 1)
	srv.testSeams.orderWriteBeforeBrokerSend = func() {
		c := srv.gatewayConnectorForTest()
		session, _ := c.CaptureSession()
		// Set once the write is bound to the real session.
		srv.testSeams.orderPlaceBroker = func(ctx context.Context, contract *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
			err := c.SubmitOrderForSessionGuarded(ctx, session, contract, order, nil)
			stopped <- d.beginStop()
			time.Sleep(time.Second)
			return err
		}
	}
	res, rerr := dispatchJSON[rpc.OrderPlaceResult](t, srv, rpc.MethodOrderPlace, rpc.OrderPlaceParams{PreviewToken: preview.PreviewToken, AcceptAddWarnings: true, Origin: rpc.OrderOriginAgent})
	select {
	case done := <-stopped:
		<-done
	default:
		t.Fatalf("the order was not sent: %+v", rerr)
	}
	orders := d.realPlaces()
	if len(orders) != 1 {
		t.Fatalf("%d orders sent, want one", len(orders))
	}
	if err := d.sim.Fill(orders[0].OrderID, 0, 0); err != nil {
		t.Fatal(err)
	}
	d.start(t, d.sim)
	if n := d.journaled(orders[0].OrderRef, orderbook.OrderJournalEventSendCompleted); n != 1 || rerr != nil || !res.Accepted {
		t.Fatalf("the send's outcome is recorded %d times, the request answered %+v: %s", n, rerr, orderLine(d.status(orders[0].OrderRef).Order))
	}
}
