// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// stopAtTheSend ends the process as the cut reaches the broker: how says in
// what state it leaves the order record. It returns the rig on a new process,
// whose first cycle has settled the record. down is how long nothing ran.
func stopAtTheSend(t *testing.T, how string, down time.Duration, edit func(*automaticSubmissionRecord)) *cutStepRig {
	t.Helper()
	r := newUnplacedCutStepRig(t)
	r.revision = r.install(r.prop)
	r.cycle()
	r.notice(r.record(r.prop.Key, r.revision))
	r.advance(31 * time.Minute)
	send := r.server.testSeams.orderPlaceBroker
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	reached, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	r.server.testSeams.orderPlaceBroker = func(ctx context.Context, c *ibkrlib.Contract, o *ibkrlib.RawOrder) error {
		err := send(ctx, c, o)
		if how == "stopped" {
			stop()
			return err
		}
		close(reached)
		<-release
		return err
	}
	first := r.engine
	go func() { defer close(done); first.runAutomaticCycle(ctx) }()
	if how == "killed" {
		// The frame left and its outcome was never written; the broker's own
		// report of the order is what the next process finds.
		<-reached
		views, _, err := r.server.loadOrderViews()
		if err != nil || len(views) != 1 {
			t.Fatalf("the sent order in the journal: %+v, %v", views, err)
		}
		ev := orderbook.OrderJournalEventFromView(views[0], orderbook.OrderJournalEventBrokerAcknowledged, r.now)
		ev.Status, ev.SendState, ev.Remaining = "Submitted", orderbook.OrderSendStateBrokerAcknowledged, views[0].Quantity
		if err := r.server.orders.orderJournal.Append(ev); err != nil {
			t.Fatal(err)
		}
	} else {
		<-done
	}
	r.advance(down)
	r.restart()
	if rec := r.rec(); rec.State != rpc.TradeProposalAutomaticSubmitting {
		t.Fatalf("%s at the send: the record reads %q, want submitting", how, rec.State)
	}
	if edit != nil {
		if err := r.engine.automatic.update(context.Background(), func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
			rec := records[automaticRecordKey(r.prop.Key, r.revision)]
			edit(rec)
			return []automaticSubmissionEvent{{At: r.now, Type: automaticEventSubmitting, Key: rec.Key, Revision: rec.Revision}}
		}); err != nil {
			t.Fatal(err)
		}
	}
	r.install(r.prop)
	r.cycle()
	if how == "killed" {
		close(release)
		<-done
	}
	r.server.testSeams.orderPlaceBroker = send
	if rec := r.rec(); rec.State != rpc.TradeProposalAutomaticSubmitted || rec.OrderRef == "" || r.sent() != 1 {
		t.Fatalf("%s at the send: recovered %+v after %d sends", how, rec, r.sent())
	}
	r.report(0)
	return r
}

// A daemon that ends as it places a cut leaves the bounds the order was
// placed under, so the next one steps the unfilled order as any other: to the
// bid, and never below the worst price of its placement.
func TestMandateCutKeepsItsBoundsAcrossARestart(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"stopped", "killed"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := stopAtTheSend(t, how, time.Minute, nil)
			if step := r.rec().Step; step == nil || step.WorstPrice != 18.75 || step.SpreadCapPct != 2 || step.Count != 0 {
				t.Fatalf("after the restart the cut carries bounds %+v, want worst price 18.75 and a 2%% cap", step)
			}
			// The mark has fallen since: a bound worked out again now would
			// lie lower than the one the order was placed under.
			r.engine.mu.Lock()
			r.engine.snapshot.Proposals[0].LimitPrice = new(18.45)
			r.engine.mu.Unlock()
			r.pass(9 * time.Minute)
			if r.sent() != 1 {
				t.Fatal("stepped before the wait had passed")
			}
			r.bid, r.ask = 18.4, 18.5
			r.pass(time.Minute)
			if r.sent() != 2 || r.lastLimit() != 18.75 {
				t.Fatalf("with the bid at 18.40: %d sends, last limit %v; want one step to the worst price 18.75", r.sent(), r.lastLimit())
			}
		})
	}
}

// Without readable bounds a recovered cut keeps its limit: they are not
// worked out again from a later mark or policy.
func TestMandateCutWithoutReadableBoundsTakesNoStepAfterARestart(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*automaticSubmissionRecord){
		"none recorded":  func(r *automaticSubmissionRecord) { r.Step = nil },
		"no worst price": func(r *automaticSubmissionRecord) { r.Step = &automaticCutStep{SpreadCapPct: 2} },
		"no spread cap":  func(r *automaticSubmissionRecord) { r.Step = &automaticCutStep{WorstPrice: 18.75} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := stopAtTheSend(t, "stopped", time.Minute, edit)
			r.pass(10 * time.Minute)
			r.pass(10 * time.Minute)
			if r.sent() != 1 {
				t.Fatalf("the limit moved to %v without bounds", r.lastLimit())
			}
		})
	}
}

// The day of a day order runs from its send, not from the restart that
// settled its record.
func TestMandateCutRecoveredADayLaterTakesNoStep(t *testing.T) {
	t.Parallel()
	r := stopAtTheSend(t, "stopped", mandateCutStepMaxAge, nil)
	r.pass(10 * time.Minute)
	if r.sent() != 1 {
		t.Fatalf("an order sent more than a day ago moved to %v", r.lastLimit())
	}
	if rec := r.rec(); rec.Step == nil || strings.Contains(rec.Reason, "moved its limit") {
		t.Fatalf("record %+v", rec)
	}
}

// A restart between two steps keeps the bounds and the count: one more step,
// no lower than the worst price of the placement, and then none.
func TestMandateCutStepsOnAfterARestartBetweenSteps(t *testing.T) {
	t.Parallel()
	r := newCutStepRig(t)
	r.pass(10 * time.Minute)
	r.report(0)
	r.restart()
	r.install(r.prop)
	r.bid, r.ask = 18.4, 18.5
	r.pass(9 * time.Minute)
	if r.sent() != 2 {
		t.Fatalf("the restart shortened the wait: %d sends", r.sent())
	}
	r.pass(time.Minute)
	if rec := r.rec(); r.sent() != 3 || r.lastLimit() != 18.75 || rec.Step.Count != 2 {
		t.Fatalf("after the restart: %d sends, last limit %v, %+v; want a second step to 18.75", r.sent(), r.lastLimit(), rec.Step)
	}
	r.report(0)
	r.pass(time.Hour)
	if r.sent() != 3 {
		t.Fatalf("a third step to %v", r.lastLimit())
	}
}
