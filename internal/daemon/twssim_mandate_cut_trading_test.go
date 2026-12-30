// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

const mandateCutPolicy = `
[mandate]
max_loss_pct = 5.0
vol_target_pct = 15.0
tax_reserve_base = 1000.0
started_at = "2026-10-01"
gap_shock_pct = 25.0
gap_room_pct = 33.3

[mandate.reduction]
unfilled_step_after_minutes = 2
unfilled_steps = 2
`

// mandateCutDesk is a daemon a scenario can restart, on a book whose calls
// carry more premium than the mandate's loss room, with the forced reduction
// pre-authorised and the standing authority armed. It returns the call.
func mandateCutDesk(t *testing.T) (*stopDesk, int) {
	t.Helper()
	setSessions(t, true)
	book, call := singleCallBook(t, 3, 55, 150)
	book.SetPosition(call, 40, 150)
	d := startStopDeskPolicies(t, twssim.Options{Book: book}, func(dir string) {
		for name, edit := range map[string]func(string) string{
			"risk-policy.toml": func(s string) string { return s + mandateCutPolicy },
			"protection-policy.toml": func(s string) string {
				return strings.Replace(s, "# pre_authorised = []", `pre_authorised = ["`+rpc.PreAuthorisedBucketMandateReduction+`"]`, 1)
			},
		} {
			path := filepath.Join(dir, name)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			edited := edit(string(raw))
			if edited == string(raw) {
				t.Fatalf("%s is unchanged", name)
			}
			if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	})
	d.armProtection()
	return d, call
}

// mandateReading has the daemon take one scheduled mandate reading now. A
// breach needs two of them five minutes apart: past moves the last one back.
func (d *stopDesk) mandateReading(past time.Duration) {
	c := &d.srv.engines.mandateVerdicts
	c.mu.Lock()
	if !c.scheduledAt.IsZero() {
		c.scheduledAt = c.scheduledAt.Add(-past)
	}
	if !c.streakAt.IsZero() {
		c.streakAt = c.streakAt.Add(-past)
	}
	c.mu.Unlock()
	d.srv.refreshMandateHistoryOnce(d.t.Context())
	d.srv.refreshMandateVerdict(d.t.Context())
}

// passVetoWindow lets the veto window of the row's waiting record end now, as
// if its notice had gone out in time, and wakes the scheduler.
func (d *stopDesk) passVetoWindow(key string) {
	d.t.Helper()
	e := d.srv.engines.tradeProposals
	if err := e.automatic.update(d.t.Context(), func(records map[string]*automaticSubmissionRecord) (events []automaticSubmissionEvent) {
		for _, r := range records {
			if r.Key == key && r.pending() && r.SubmitAt.After(e.clock()) {
				now := e.clock()
				r.CreatedAt, r.NoticedAt, r.SubmitAt = now.Add(-31*time.Minute), now.Add(-31*time.Minute), now.Add(-time.Second)
				events = append(events, automaticSubmissionEvent{At: now, Type: automaticEventRescheduled, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, SubmitAt: r.SubmitAt})
			}
		}
		return events
	}); err != nil && !strings.Contains(err.Error(), "context canceled") {
		d.t.Fatal(err)
	}
	e.Kick()
}

// The daemon is stopped as its forced reduction reaches the broker, so the
// outcome of the send is in the order record alone. The next daemon finds the
// order working and unfilled in a market that has fallen through it: it moves
// that one order's limit to the worst price the order was placed under, and
// no lower, and sends no second order.
func TestSimulatedTWSMandateCutKeepsItsBoundsAcrossARestart(t *testing.T) {
	d, call := mandateCutDesk(t)
	d.mandateReading(0)
	d.mandateReading(6 * time.Minute)
	row := d.exitRow(call, rpc.TradeProposalBucketMandateReduction)
	worst := queuedDefaultWorstPrice(rpc.OrderActionSell, *row.LimitPrice, row.Contract)

	srv := d.srv
	stopped := make(chan (<-chan struct{}), 1)
	srv.testSeams.orderWriteBeforeBrokerSend = func() {
		c := srv.gatewayConnectorForTest()
		session, _ := c.CaptureSession()
		srv.testSeams.orderPlaceBroker = func(ctx context.Context, contract *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
			err := c.SubmitOrderForSessionGuarded(ctx, session, contract, order, nil)
			stopped <- d.beginStop()
			return err
		}
	}
	// The daemon's own executor places the cut once its window has passed.
	var stopping <-chan struct{}
	d.waitFor("the forced reduction at the broker", 60*time.Second, func() bool {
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
	sent := d.realPlaces()
	if len(sent) != 1 || sent[0].ConID != call || sent[0].Action != rpc.OrderActionSell || sent[0].LimitPrice <= worst {
		t.Fatalf("the forced reduction on the wire: %+v, worst price %v", sent, worst)
	}

	// While no daemon runs the bid falls through the worst price.
	if err := d.sim.SetTouch(call, worst-0.10, worst-0.08); err != nil {
		t.Fatal(err)
	}
	d.start(t, d.sim)
	// The step's two minutes pass in short moves: a refresh under way across
	// one long move would leave proposals too old to step on.
	stepWait := func() {
		for range 4 {
			d.advance(30 * time.Second)
		}
		d.advance(time.Second)
	}
	var rec automaticSubmissionRecord
	d.waitFor("the cut in the next daemon's record", 30*time.Second, func() bool {
		for _, r := range d.automaticRecords(row.Key) {
			if r.OrderRef == sent[0].OrderRef {
				rec = r
			}
		}
		return rec.State == rpc.TradeProposalAutomaticSubmitted
	})
	d.waitStatus(rec.OrderRef, func(v rpc.OrderView) bool { return v.Open && v.ModifyEligible })
	d.mandateReading(0)
	if n := len(d.realPlaces()); n != 1 {
		t.Fatalf("%d orders on the wire before the wait had passed", n)
	}
	stepWait()
	stepped := func() bool { return len(d.realPlaces()) > 1 }
	if !d.drive(60*time.Second, func() bool { d.mandateReading(3 * time.Minute); return stepped() }) {
		now, _ := d.srv.engines.tradeProposals.automatic.get(rec.Key, rec.Revision)
		t.Fatalf("the recovered cut rests at %v with the bid at %.2f; its record holds the bounds %+v, reason %q", sent[0].LimitPrice, worst-0.10, now.Step, now.Reason)
	}
	// The next step's wait passes as well: the limit is at its lowest.
	stepWait()
	d.advance(time.Second)
	sent = d.realPlaces()
	if len(sent) != 2 || sent[1].OrderID != sent[0].OrderID || sent[1].Quantity != sent[0].Quantity || sent[1].LimitPrice != worst {
		t.Fatalf("after the restart the broker got %+v; want the one order moved to its worst price %v", sent, worst)
	}
	if b := brokerOrder(t, d.sim, sent[0].OrderID); b.Status != "Submitted" || b.Filled != 0 || b.LimitPrice != worst {
		t.Fatalf("the broker holds %+v", b)
	}
}
