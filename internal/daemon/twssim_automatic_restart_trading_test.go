// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// stopCutAtTheSend has the daemon's own scheduler send its forced reduction,
// stops the daemon at the given point of that send, and returns the row once
// the daemon is down. Nothing has reached the broker then.
func (d *stopDesk) stopCutAtTheSend(call int, at string) rpc.TradeProposal {
	d.t.Helper()
	d.mandateReading(0)
	d.mandateReading(6 * time.Minute)
	row := d.exitRow(call, rpc.TradeProposalBucketMandateReduction)
	stopped := make(chan (<-chan struct{}), 1)
	seams := &d.srv.testSeams
	switch at {
	case stopBeforeJournal:
		seams.orderReserveBrokerID = func(ctx context.Context) (int, error) {
			stopped <- d.beginStop()
			return 0, ctx.Err()
		}
	case stopBeforeFrame:
		seams.orderWriteBeforeBrokerSend = func() { stopped <- d.beginStop() }
	case stopUnclear:
		seams.orderWriteBeforeBrokerSend = func() {
			// Set once the write is bound to the real session.
			seams.orderPlaceBroker = func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error {
				stopped <- d.beginStop()
				return errors.New("synthetic: the connection ended during the write")
			}
		}
	}
	var stopping <-chan struct{}
	d.waitFor("the stop at the send", 60*time.Second, func() bool {
		select {
		case stopping = <-stopped:
			return true
		default:
		}
		d.passVetoWindow(row.Key)
		time.Sleep(200 * time.Millisecond)
		return false
	})
	<-stopping
	if sent := d.realPlaces(); len(sent) != 0 {
		d.t.Fatalf("stopped %s, but the broker got %+v", at, sent)
	}
	return row
}

// cutRecord is the scheduler's record of the row's revision.
func (d *stopDesk) cutRecord(row rpc.TradeProposal) automaticSubmissionRecord {
	d.t.Helper()
	rec, ok := d.srv.engines.tradeProposals.automatic.get(row.Key, row.Revision)
	if !ok {
		d.t.Fatalf("no record of the cut at its revision; the row has %+v", d.automaticRecords(row.Key))
	}
	return rec
}

// The daemon is stopped before its forced reduction leaves. The next one
// proves from the order journal and the broker that nothing was sent, sends
// one order at the market it finds, and none after that, over another restart.
func TestSimulatedTWSUnsentCutIsSentOnceAfterARestart(t *testing.T) {
	for _, at := range stopsUnsent {
		t.Run(at, func(t *testing.T) {
			d, call := mandateCutDesk(t)
			row := d.stopCutAtTheSend(call, at)
			touch := *row.LimitPrice * 0.95
			touch = float64(int(touch*20)) / 20
			if err := d.sim.SetTouch(call, touch-0.05, touch+0.05); err != nil {
				t.Fatal(err)
			}
			d.start(t, d.sim)
			d.waitFor("the one retry at the broker", 90*time.Second, func() bool {
				d.mandateReading(0)
				d.srv.engines.tradeProposals.Kick()
				time.Sleep(300 * time.Millisecond)
				if rec := d.cutRecord(row); rec.terminal() && rec.State != rpc.TradeProposalAutomaticSubmitted {
					t.Fatalf("the record ended as %s: %s", rec.State, rec.Reason)
				}
				return len(d.realPlaces()) > 0
			})
			d.waitFor("the outcome of the retry", 15*time.Second, func() bool { return d.cutRecord(row).State == rpc.TradeProposalAutomaticSubmitted })
			rec, sent := d.cutRecord(row), d.realPlaces()
			if sent[0].ConID != call || sent[0].Action != rpc.OrderActionSell || sent[0].Quantity != float64(row.Quantity) || sent[0].LimitPrice < touch-0.05 || sent[0].LimitPrice > touch+0.05 {
				t.Fatalf("the retry on the wire: %+v, want %d at the market of the restart, %.2f", sent[0], row.Quantity, touch)
			}
			if rec.OrderRef != sent[0].OrderRef || rec.RetriedAt.IsZero() || rec.Step == nil || rec.Step.WorstPrice <= 0 || !strings.Contains(rec.Reason, "was sent once more") {
				t.Fatalf("the record of the retry: %+v", rec)
			}
			d.stop()
			d.start(t, d.sim)
			d.waitStatus(rec.OrderRef, func(v rpc.OrderView) bool { return v.Open })
			for range 3 {
				d.mandateReading(0)
				d.srv.engines.tradeProposals.Kick()
				time.Sleep(500 * time.Millisecond)
			}
			if sent = d.realPlaces(); len(sent) != 1 {
				t.Fatalf("%d orders reached the broker, want one: %+v", len(sent), sent)
			}
			if b := brokerOrder(t, d.sim, sent[0].OrderID); b.Status != "Submitted" {
				t.Fatalf("the broker holds %+v", b)
			}
		})
	}
}

// The connection ends during the write, so nobody can say whether the order
// left. The next daemon sends nothing, although the broker shows no order.
func TestSimulatedTWSUnclearCutIsNotSentAgainAfterARestart(t *testing.T) {
	d, call := mandateCutDesk(t)
	row := d.stopCutAtTheSend(call, stopUnclear)
	d.start(t, d.sim)
	d.waitFor("the settled record", 60*time.Second, func() bool {
		d.srv.engines.tradeProposals.Kick()
		time.Sleep(200 * time.Millisecond)
		return d.cutRecord(row).terminal()
	})
	for range 5 {
		d.mandateReading(0)
		d.exitRowServed(call)
		d.srv.engines.tradeProposals.Kick()
		time.Sleep(500 * time.Millisecond)
	}
	rec := d.cutRecord(row)
	if sent := d.realPlaces(); len(sent) != 0 || rec.State != rpc.TradeProposalAutomaticFailed || !strings.Contains(rec.Reason, "outcome unknown across the restart") {
		t.Fatalf("%d orders sent, record %s: %s", len(sent), rec.State, rec.Reason)
	}
}

// exitRowServed waits until the restarted daemon serves the contract's cut,
// so that its silence is a decision and not an empty set.
func (d *stopDesk) exitRowServed(call int) {
	d.t.Helper()
	d.waitFor("the cut's row", 60*time.Second, func() bool {
		for _, p := range d.srv.engines.tradeProposals.Snapshot(false).Proposals {
			if p.Contract.ConID == call && p.Bucket == rpc.TradeProposalBucketMandateReduction {
				return true
			}
		}
		time.Sleep(200 * time.Millisecond)
		return false
	})
}
