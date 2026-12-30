// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Where a send is when the daemon is stopped. The first two leave nothing at
// the broker: the order journal holds no attempt, or an attempt the transport
// proves unsent.
const (
	stopBeforeJournal = "before the attempt is journaled"
	stopBeforeFrame   = "before the first byte"
	stopUnclear       = "with the outcome unknown"
	stopReached       = "after the order left"
)

var stopsUnsent = []string{stopBeforeJournal, stopBeforeFrame}

// stopDuringSend runs one cycle whose send is cut off by the daemon's stop at
// the given point. The record keeps the intent and nothing of the outcome.
func (r *cutStepRig) stopDuringSend(at string) {
	r.t.Helper()
	seams := &r.server.testSeams
	reserve, before, place := seams.orderReserveBrokerID, seams.orderWriteBeforeBrokerSend, seams.orderPlaceBroker
	defer func() {
		seams.orderReserveBrokerID, seams.orderWriteBeforeBrokerSend, seams.orderPlaceBroker = reserve, before, place
	}()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	stopped := false
	halt := func() { stopped = true; stop() }
	switch at {
	case stopBeforeJournal:
		seams.orderReserveBrokerID = func(ctx context.Context) (int, error) { halt(); return 0, ctx.Err() }
	case stopBeforeFrame:
		seams.orderWriteBeforeBrokerSend = halt
	case stopUnclear:
		seams.orderPlaceBroker = func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error {
			halt()
			return errors.New("synthetic: the connection was cut off")
		}
	case stopReached:
		seams.orderPlaceBroker = func(ctx context.Context, c *ibkrlib.Contract, o *ibkrlib.RawOrder) error {
			defer halt()
			return place(ctx, c, o)
		}
	}
	r.engine.runAutomaticCycle(ctx)
	if rec := r.rec(); !stopped || rec.State != rpc.TradeProposalAutomaticSubmitting {
		r.t.Fatalf("stopped %s (%v): the record reads %q, want submitting: %s", at, stopped, rec.State, rec.Reason)
	}
}

// stoppedCutRig is a mandate cut whose first send the daemon's stop cut off,
// on a new process that has not run a cycle yet.
func stoppedCutRig(t *testing.T, at string) *cutStepRig {
	t.Helper()
	r := newUnplacedCutStepRig(t)
	r.revision = r.install(r.prop)
	r.cycle()
	r.notice(r.record(r.prop.Key, r.revision))
	r.advance(31 * time.Minute)
	r.stopDuringSend(at)
	r.nextProcess()
	return r
}

// nextProcess starts a new process a minute later, with its first proposals.
func (r *cutStepRig) nextProcess() {
	r.t.Helper()
	r.advance(time.Minute)
	r.restart()
	if got := r.install(r.prop); got != r.revision {
		r.t.Fatalf("the restarted row carries revision %s, want %s", got, r.revision)
	}
}

// cycles runs n scheduler passes, two minutes apart.
func (r *cutStepRig) cycles(n int) {
	for range n {
		r.cycle()
		r.advance(2 * time.Minute)
	}
}

// settledUnsent asserts that no order was sent since, and that the record is
// final and says why.
func (r *cutStepRig) settledUnsent(sent int, words ...string) {
	r.t.Helper()
	r.cycles(3)
	rec := r.rec()
	if r.sent() != sent || rec.State != rpc.TradeProposalAutomaticFailed || !rec.FailureFinal {
		r.t.Fatalf("%d orders sent, want %d; record %s (final %v): %s", r.sent(), sent, rec.State, rec.FailureFinal, rec.Reason)
	}
	for _, w := range words {
		if !strings.Contains(rec.Reason, w) {
			r.t.Fatalf("reason %q does not say %q", rec.Reason, w)
		}
	}
}

// sentOnce asserts that exactly one order left and its record says so.
func (r *cutStepRig) sentOnce() {
	r.t.Helper()
	if rec := r.rec(); r.sent() != 1 || rec.State != rpc.TradeProposalAutomaticSubmitted {
		r.t.Fatalf("%d orders sent, want one; record %s: %s", r.sent(), rec.State, rec.Reason)
	}
}

// stillWaiting asserts that nothing left and the retry is not used.
func (r *cutStepRig) stillWaiting() {
	r.t.Helper()
	if rec := r.rec(); r.sent() != 0 || rec.terminal() || !rec.RetriedAt.IsZero() {
		r.t.Fatalf("%d orders sent, want none and a waiting record; record %s: %s", r.sent(), rec.State, rec.Reason)
	}
}

// storedRecord is the record as daemon.db holds it.
func (r *cutStepRig) storedRecord() automaticSubmissionRecord {
	r.t.Helper()
	doc, ok, err := r.core.GetStateDocument(context.Background(), stateio.DaemonStateScope, automaticStateKind)
	if err != nil || !ok {
		r.t.Fatalf("stored records: %v %v", ok, err)
	}
	var parsed automaticSubmissionDocument
	if err := json.Unmarshal(doc.JSON, &parsed); err != nil {
		r.t.Fatal(err)
	}
	for _, rec := range parsed.Records {
		if rec.Key == r.prop.Key && rec.Revision == r.revision {
			return rec
		}
	}
	r.t.Fatal("the record is not stored")
	return automaticSubmissionRecord{}
}

// edit changes the record as a test needs it.
func (r *cutStepRig) edit(change func(*automaticSubmissionRecord)) {
	r.t.Helper()
	if err := r.engine.automatic.update(context.Background(), func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		rec := records[automaticRecordKey(r.prop.Key, r.revision)]
		change(rec)
		return []automaticSubmissionEvent{{At: r.now, Type: automaticEventSubmitting, Key: rec.Key, Revision: rec.Revision}}
	}); err != nil {
		r.t.Fatal(err)
	}
}

// A reduction the stop kept from leaving goes once after the restart, at the
// market of the restart and with bounds worked out for the fresh row.
func TestUnsentAutomaticReductionIsSentOnceAfterARestart(t *testing.T) {
	t.Parallel()
	for _, at := range stopsUnsent {
		t.Run(at, func(t *testing.T) {
			t.Parallel()
			r := stoppedCutRig(t, at)
			first := r.rec()
			r.prop.LimitPrice = new(24.0)
			r.install(r.prop)
			r.bid, r.ask = 23.9, 24.1
			r.cycle()
			r.sentOnce()
			rec := r.rec()
			if got := r.lastLimit(); got != 23.95 {
				t.Fatalf("sent at %v, want 23.95 from the fresh quote", got)
			}
			if rec.PreviewTokenID == first.PreviewTokenID || rec.PreviewTokenID == "" {
				t.Fatal("the retry reused the first preview")
			}
			if rec.Step == nil || rec.Step.WorstPrice != 18 {
				t.Fatalf("the retry's bounds are %+v, want a worst price of 18.00 for the fresh mark", rec.Step)
			}
			if !strings.Contains(rec.Reason, "not sent before the daemon restarted") || !strings.Contains(rec.Reason, "once more") {
				t.Fatalf("reason %q does not say it was sent once more", rec.Reason)
			}
			r.cycles(3)
			r.nextProcess()
			r.cycles(3)
			r.sentOnce()
		})
	}
}

// A protective stop is retried as a reduction is.
func TestUnsentProtectiveStopIsSentOnceAfterARestart(t *testing.T) {
	t.Parallel()
	rig := newAutomaticTradingRig(t, automaticTrailingStopAuthority)
	r := &cutStepRig{automaticTestRig: rig, broker: &brokerCallLog{}}
	r.broker.install(rig.server)
	r.prop = rig.stopProposal()
	r.revision = r.install(r.prop)
	r.cycle()
	r.notice(r.rec())
	r.advance(31 * time.Minute)
	r.stopDuringSend(stopBeforeFrame)
	r.nextProcess()
	r.cycles(3)
	r.sentOnce()
}

// The one retry is recorded before it is sent, so a stop during the retry
// leaves no third attempt, wherever it lands.
func TestUnsentAutomaticReductionIsNeverTriedAThirdTime(t *testing.T) {
	t.Parallel()
	for _, first := range stopsUnsent {
		for _, second := range stopsUnsent {
			t.Run(first+", then "+second, func(t *testing.T) {
				t.Parallel()
				r := stoppedCutRig(t, first)
				r.stopDuringSend(second)
				if r.storedRecord().RetriedAt.IsZero() {
					t.Fatal("the retry was on its way without being recorded")
				}
				r.nextProcess()
				r.settledUnsent(0, "not sent again")
			})
		}
	}
}

// A process that ends before the retry begins has not used it.
func TestRestartBeforeTheRetryBeginsKeepsIt(t *testing.T) {
	t.Parallel()
	r := stoppedCutRig(t, stopBeforeFrame)
	r.inventoryErr = errors.New("the gateway is not connected yet")
	r.cycles(2)
	r.stillWaiting()
	r.nextProcess()
	r.inventoryErr = nil
	r.cycles(3)
	r.sentOnce()
}

func TestAutomaticSendThatMayHaveLeftIsNotRetried(t *testing.T) {
	t.Parallel()
	t.Run(stopUnclear, func(t *testing.T) {
		t.Parallel()
		stoppedCutRig(t, stopUnclear).settledUnsent(0, "unknown across the restart", "not retried")
	})
	t.Run(stopReached, func(t *testing.T) {
		t.Parallel()
		r := stoppedCutRig(t, stopReached)
		r.cycles(3)
		r.sentOnce()
		if rec := r.rec(); !strings.Contains(rec.Reason, "reached the broker") {
			t.Fatalf("reason %q", rec.Reason)
		}
	})
}

// Whatever leaves room for doubt about the first attempt ends it, also when
// the doubt is gone later.
func TestAutomaticRetryNeedsProofThatNothingWasSent(t *testing.T) {
	t.Parallel()
	own := func(orderID int, ref string) ibkrlib.OrderLifecycleEvent {
		o := handOrder(4242)
		o.ClientID, o.OrderID, o.OrderRef = 31, orderID, ref
		return o
	}
	for name, tc := range map[string]struct {
		at    string
		doubt func(*cutStepRig)
	}{
		"the broker acknowledged it later": {stopBeforeFrame, func(r *cutStepRig) {
			events := journalEventsForToken(r.t, r.server, r.rec().PreviewTokenID)
			ev := events[len(events)-1]
			ev.At, ev.AttemptID, ev.SendDisposition, ev.TransmitOrigin, ev.ActionKind = r.now, "", "", "", ""
			ev.Type, ev.Status, ev.SendState = orderbook.OrderJournalEventBrokerAcknowledged, "Submitted", orderbook.OrderSendStateBrokerAcknowledged
			if err := r.server.orders.orderJournal.Append(ev); err != nil {
				r.t.Fatal(err)
			}
		}},
		"the journal lacks the preview": {stopBeforeJournal, func(r *cutStepRig) {
			r.edit(func(rec *automaticSubmissionRecord) { rec.PreviewTokenID = "a-token-the-journal-lacks" })
		}},
		"the record names no preview": {stopBeforeJournal, func(r *cutStepRig) {
			r.edit(func(rec *automaticSubmissionRecord) { rec.PreviewTokenID = "" })
		}},
		"the broker works an order the journal lacks": {stopBeforeJournal, func(r *cutStepRig) {
			r.brokerOrders = []ibkrlib.OrderLifecycleEvent{own(4711, "")}
		}},
		"the broker works the first attempt": {stopBeforeFrame, func(r *cutStepRig) {
			r.brokerOrders = []ibkrlib.OrderLifecycleEvent{own(0, journalEventsForToken(r.t, r.server, r.rec().PreviewTokenID)[0].OrderRef)}
		}},
		"the broker executed an order the journal lacks": {stopBeforeJournal, func(r *cutStepRig) {
			r.executions = []ibkrlib.OrderLifecycleEvent{{Type: ibkrlib.OrderLifecycleEventExecDetails, ClientID: 31, ClientIDPresent: true, OrderID: 4711,
				ExecID: "x1", Symbol: "SYN", ConID: 101, ExecutionSide: "SLD", Shares: 40}}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := stoppedCutRig(t, tc.at)
			tc.doubt(r)
			r.settledUnsent(0)
			r.brokerOrders, r.executions = nil, nil
			r.settledUnsent(0)
		})
	}
}

// Evidence that cannot be read is waited for, never assumed: nothing is sent
// while it is missing, and once it reads the retry goes.
func TestAutomaticRetryWaitsForUnreadableEvidence(t *testing.T) {
	t.Parallel()
	for _, missing := range []string{"open orders", "executions", "order journal"} {
		t.Run(missing, func(t *testing.T) {
			t.Parallel()
			r := stoppedCutRig(t, stopBeforeFrame)
			journal, noAnswer := r.server.orders.orderJournal, errors.New("no answer")
			switch missing {
			case "open orders":
				r.inventoryErr = noAnswer
			case "executions":
				r.executionsErr = noAnswer
			case "order journal":
				r.server.orders.orderJournal = unreadableJournal(t)
			}
			r.cycles(3)
			r.stillWaiting()
			r.inventoryErr, r.executionsErr, r.server.orders.orderJournal = nil, nil, journal
			r.cycles(1)
			r.sentOnce()
		})
	}
}

// unreadableJournal is an order journal whose store is closed.
func unreadableJournal(t *testing.T) *orderbook.OrderJournalStore {
	t.Helper()
	core, err := corestore.Open(context.Background(), corestore.Options{Path: filepath.Join(privateTestDir(t), "closed.db")})
	if err != nil {
		t.Fatal(err)
	}
	journal := orderbook.NewOrderJournalStore("")
	if err := journal.UseCoreStore(core); err != nil {
		t.Fatal(err)
	}
	if err := core.Close(); err != nil {
		t.Fatal(err)
	}
	return journal
}

// What does not reduce risk is not retried: a cash sweep, or a buy.
func TestAutomaticSubmissionThatDoesNotReduceRiskIsNotRetried(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*automaticSubmissionRecord){
		"a cash sweep": func(r *automaticSubmissionRecord) {
			r.Bucket, r.EngineBucket = rpc.PreAuthorisedBucketCashSweep, rpc.TradeProposalBucketCashSweep
		},
		"a strategy's buy": func(r *automaticSubmissionRecord) {
			r.EngineBucket, r.Action = rpc.TradeProposalBucketStrategyRebalance, rpc.OrderActionBuy
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := stoppedCutRig(t, stopBeforeFrame)
			r.edit(change)
			r.settledUnsent(0, "not retried")
		})
	}
}

// The owner's veto holds before the retry is decided and while it waits.
func TestVetoHoldsAgainstTheRetryAfterARestart(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"before the first cycle", "while it waits"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			r := stoppedCutRig(t, stopBeforeFrame)
			if when == "while it waits" {
				r.executionsErr = errors.New("no answer")
				r.cycle()
			}
			res, err := r.engine.Veto(context.Background(), rpc.TradeProposalVetoParams{Key: r.prop.Key, Origin: rpc.OrderOriginHumanTTY})
			if err != nil || !res.Accepted {
				t.Fatalf("veto: %+v, %v", res, err)
			}
			r.executionsErr = nil
			r.cycles(3)
			if rec := r.rec(); r.sent() != 0 || rec.State != rpc.TradeProposalAutomaticVetoed {
				t.Fatalf("%d orders sent after the veto, record %s: %s", r.sent(), rec.State, rec.Reason)
			}
			r.nextProcess()
			r.cycles(3)
			if r.sent() != 0 {
				t.Fatal("a later process sent the vetoed order")
			}
		})
	}
}

// The gates that end a waiting submission end the retry for good; the ones
// that only hold it hold the retry too.
func TestRetryAfterARestartPassesEveryGate(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(*cutStepRig){
		"disarmed": func(r *cutStepRig) {
			r.disarmStanding()
			r.settledUnsent(0, "disarmed")
		},
		"armed again": func(r *cutStepRig) {
			r.disarmStanding()
			r.armStanding("protect")
			r.settledUnsent(0, "armed again")
		},
		"the row is gone": func(r *cutStepRig) {
			r.install()
			r.cycle()
			r.install(r.prop)
			r.settledUnsent(0, "disappeared")
		},
		"the revision changed": func(r *cutStepRig) {
			changed := r.install(r.mandateProposal(automaticTestStockRow(), 39, 1, 1))
			r.settledUnsent(0, "not sent again")
			if rec := r.record(r.prop.Key, changed); rec.State != rpc.TradeProposalAutomaticPending || !rec.NoticedAt.IsZero() || !rec.SubmitAt.After(r.now) {
				r.t.Fatalf("the new revision did not start its own notice and window: %+v", rec)
			}
		},
		"another day": func(r *cutStepRig) {
			r.advance(24 * time.Hour)
			r.install(r.prop)
			r.settledUnsent(0, "not retried")
		},
		"the day ends while it waits": func(r *cutStepRig) {
			r.executionsErr = errors.New("no answer")
			r.cycle()
			r.advance(24 * time.Hour)
			r.executionsErr = nil
			r.install(r.prop)
			r.settledUnsent(0, "not sent again")
		},
		"frozen": func(r *cutStepRig) {
			r.server.policies.platformSettings = frozenPlatformSettings()
			r.cycles(3)
			r.stillWaiting()
			r.server.policies.platformSettings = nil
			r.cycles(3)
			r.sentOnce()
		},
		"a freeze at the send": func(r *cutStepRig) {
			r.server.testSeams.orderWriteBeforeBrokerSend = func() { r.server.policies.platformSettings = frozenPlatformSettings() }
			r.cycle()
			r.server.testSeams.orderWriteBeforeBrokerSend = nil
			r.server.policies.platformSettings = nil
			r.settledUnsent(0)
		},
		"a hand order": func(r *cutStepRig) {
			r.brokerOrders = []ibkrlib.OrderLifecycleEvent{handOrder(7777)}
			r.cycles(3)
			r.stillWaiting()
			if got := r.rec().HoldReason; got != automaticHoldHandOrder {
				r.t.Fatalf("held for %q", got)
			}
			r.brokerOrders = nil
			r.cycles(1)
			r.sentOnce()
		},
		"no quote": func(r *cutStepRig) {
			quote := r.server.testSeams.orderPreviewQuote
			r.server.testSeams.orderPreviewQuote = func(_ context.Context, c rpc.ContractParams, _ time.Duration) (rpc.OrderQuoteSnapshot, error) {
				return rpc.OrderQuoteSnapshot{Symbol: c.Symbol, DataType: rpc.MarketDataLive}, nil
			}
			r.cycles(2)
			r.stillWaiting()
			r.server.testSeams.orderPreviewQuote = quote
			r.cycles(1)
			r.sentOnce()
		},
		"the row is blocked for a moment": func(r *cutStepRig) {
			blocked := r.prop
			blocked.State, blocked.Blockers = rpc.TradeProposalStateBlocked, []rpc.TradingBlocker{{Code: "quote_unavailable"}}
			r.install(blocked)
			r.cycles(2)
			r.stillWaiting()
			r.install(r.prop)
			r.cycles(1)
			r.sentOnce()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			run(stoppedCutRig(t, stopBeforeFrame))
		})
	}
}

// While the retry waits, the owner reads that the order was not sent and goes
// once more. The stored record keeps the state an earlier build settles
// without sending.
func TestWaitingRetryIsServedAndStoredAsUnsettled(t *testing.T) {
	t.Parallel()
	r := stoppedCutRig(t, stopBeforeFrame)
	r.executionsErr = errors.New("no answer")
	r.cycle()
	a := r.engine.Snapshot(false).Proposals[0].Automatic
	if a == nil || a.State != rpc.TradeProposalAutomaticPending || !a.RestartRetry || !strings.Contains(a.Reason, "not sent before the daemon restarted") {
		t.Fatalf("served %+v", a)
	}
	if rec := r.storedRecord(); rec.State != rpc.TradeProposalAutomaticSubmitting || rec.PreviewTokenID == "" {
		t.Fatalf("stored state %q", rec.State)
	}
}
