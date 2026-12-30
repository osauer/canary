// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// restoreRig is a closeLinkRig whose stop has no group, so that every sale of
// the 70 held first cancels it. The broker gives each order an ID of its own
// and answers each stop it is sent with stopAnswer.
type restoreRig struct {
	*closeLinkRig
	saleErr    error
	stopErr    error
	stopAnswer string
	executions []ibkrlib.OrderLifecycleEvent
	atSale     func()
	stops      []*ibkrlib.RawOrder
}

func newRestoreRig(t *testing.T) *restoreRig {
	t.Helper()
	r := &restoreRig{closeLinkRig: newCloseLinkRig(t, false, ""), stopAnswer: "Submitted",
		saleErr: ibkrlib.WithSendDisposition(errors.New("synthetic: refused at the wire"), ibkrlib.SendDispositionDefinitelyUnsent)}
	r.srv.testSeams.protectiveOCAConfirmWaitForTest = 3 * time.Second
	r.srv.engines.tradeProposals = &proposalEngine{server: r.srv, now: r.srv.now, executionsForTest: func(context.Context) (ibkrlib.ExecutionsSnapshot, error) {
		return ibkrlib.ExecutionsSnapshot{Complete: true, AsOf: r.clock(), Executions: r.executions}, nil
	}}
	next := 1002
	r.srv.testSeams.orderReserveBrokerID = func(context.Context) (int, error) { next++; return next, nil }
	place := r.srv.testSeams.orderPlaceBroker
	r.srv.testSeams.orderPlaceBroker = func(ctx context.Context, contract *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
		switch {
		case order.OrderID == 1002:
			return place(ctx, contract, order)
		case order.OrderType != rpc.OrderTypeTRAIL:
			r.mu.Lock()
			r.stopRemaining = 0 // the broker lists the cancelled stop no more
			r.mu.Unlock()
			if r.atSale != nil {
				r.atSale()
			}
			return r.saleErr
		}
		copied := *order
		r.stops = append(r.stops, &copied)
		if r.stopErr != nil {
			return r.stopErr
		}
		if r.stopAnswer != "" {
			go func() {
				time.Sleep(20 * time.Millisecond)
				line := closeLinkContract(false)
				ev := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: copied.OrderID, ClientID: 31, ClientIDPresent: true, Account: "DU1234567", OrderRef: copied.OrderRef,
					Symbol: line.Symbol, SecType: line.SecType, ConID: line.ConID, Currency: line.Currency, Action: rpc.OrderActionSell, OrderType: rpc.OrderTypeTRAIL, TIF: copied.TIF,
					TotalQuantity: float64(copied.TotalQty), Remaining: float64(copied.TotalQty), AuxPrice: copied.AuxPrice, TrailStopPrice: copied.TrailStopPrice, OcaGroup: copied.OcaGroup, OcaType: copied.OcaType, Status: r.stopAnswer}
				r.srv.appendOrderLifecycleEvent(ev)
				ev.Type = ibkrlib.OrderLifecycleEventStatus
				r.srv.appendOrderLifecycleEvent(ev)
			}()
		}
		return nil
	}
	return r
}

// sell places a sale of the whole line, which fails, and returns what the
// reader is told.
func (r *restoreRig) sell(t *testing.T) string {
	t.Helper()
	_, err := r.place(t, r.previewSell(t, 70))
	if err == nil {
		t.Fatal("the sale was accepted")
	}
	return err.Error()
}

func (r *restoreRig) record(t *testing.T) orderbook.StopRestore {
	t.Helper()
	doc, _, err := r.srv.stopRestores(t.Context())
	if err != nil || len(doc.Restores) != 1 {
		t.Fatalf("records %+v, %v; want one", doc.Restores, err)
	}
	for _, rec := range doc.Restores {
		return rec
	}
	panic("unreachable")
}

// The stop is placed once more on its own terms, in a group of its own.
func TestAStopComesBackOnItsOwnTerms(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t)
	told := r.sell(t)
	if len(r.stops) != 1 || !strings.Contains(told, "Canary put its stop ord-prot back: 70 shares of SYW at 90.00") {
		t.Fatalf("stops %+v, told %s", r.stops, told)
	}
	got := r.stops[0]
	if got.TotalQty != 70 || got.Action != rpc.OrderActionSell || got.AuxPrice != 8.5 || got.TrailStopPrice < 90 || got.TIF != rpc.OrderTIFGTC ||
		got.OcaGroup != protectiveOCAGroupFor(got.OrderRef) || got.OcaType != protectiveOCAType {
		t.Errorf("the stop that came back: %+v", got)
	}
	r.srv.runStopRestores(t.Context())
	if rec := r.record(t); rec.State != orderbook.StopRestoreDone || len(r.stops) != 1 {
		t.Errorf("record %+v, %d stops", rec, len(r.stops))
	}
	if made := decisionEvents(t, r.srv, "protective_oca.restore"); len(made) != 1 || made[0].Outcome != decisionSent {
		t.Errorf("decisions %+v", made)
	}
}

// Whatever leaves a doubt places no stop, now or on a later look, and says
// how many shares are without it, at what price it stood, and why.
func TestNoStopComesBackWhileADoubtRemains(t *testing.T) {
	t.Parallel()
	line := closeLinkContract(false)
	order := func(ref string, id int, qty float64) ibkrlib.OrderLifecycleEvent {
		return ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: id, ClientID: 31, ClientIDPresent: true, Account: "DU1234567", OrderRef: ref, Symbol: line.Symbol,
			SecType: line.SecType, ConID: line.ConID, Currency: line.Currency, Action: rpc.OrderActionSell, OrderType: rpc.OrderTypeLMT, TotalQuantity: qty, Remaining: qty, Status: "Submitted"}
	}
	for _, tc := range []struct {
		name  string
		setup func(r *restoreRig)
		state string
		why   string
	}{
		{"the sale may have left", func(r *restoreRig) {
			r.saleErr = ibkrlib.WithSendDisposition(errors.New("synthetic: broken off"), ibkrlib.SendDispositionMayHaveWritten)
		}, orderbook.StopRestoreWaiting, "may have reached the broker"},
		{"the broker lists the sale all the same", func(r *restoreRig) {
			r.atSale = func() { r.hand = append(r.hand, order("", 1003, 70)) }
		}, orderbook.StopRestoreWaiting, "the broker reports this order"},
		{"an execution of the sale all the same", func(r *restoreRig) {
			r.atSale = func() { r.executions = append(r.executions, order("", 1003, 70)) }
		}, orderbook.StopRestoreWaiting, "the broker reports this order"},
		{"no answer on today's executions", func(r *restoreRig) {
			r.srv.engines.tradeProposals.executionsForTest = func(context.Context) (ibkrlib.ExecutionsSnapshot, error) {
				return ibkrlib.ExecutionsSnapshot{}, errors.New("synthetic: no answer")
			}
		}, orderbook.StopRestoreWaiting, "executions of today cannot be read"},
		{"the position cannot be read", func(r *restoreRig) {
			r.atSale = func() {
				r.srv.testSeams.protectiveStopGuardPositionsForTest = func(context.Context, stateio.BrokerScope) ([]*ibkrlib.RawPosition, bool) { return nil, false }
			}
		}, orderbook.StopRestoreWaiting, "the current position cannot be read"},
		{"the price has reached the stop", func(r *restoreRig) {
			r.atSale = func() { r.srv.testSeams.orderPreviewQuote = fixedPreviewQuote(90, 90.2) }
		}, orderbook.StopRestoreFailed, "the price is already at or below the stop (90.00 now), so the stop would sell at once"},
		{"the last trade has reached the stop", func(r *restoreRig) {
			r.atSale = func() { r.srv.testSeams.orderPreviewQuote = quoteWith(90.5, 89.9, rpc.MarketDataLive) }
		}, orderbook.StopRestoreFailed, "(89.90 now)"},
		{"the price reaches the stop during the review", func(r *restoreRig) {
			r.atSale = func() {
				r.srv.testSeams.orderPreviewWhatIf = func(context.Context, rpc.OrderDraft) (rpc.OrderWhatIfResult, error) {
					r.srv.testSeams.orderPreviewQuote = fixedPreviewQuote(88, 88.2)
					return rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusAccepted, Available: true}, nil
				}
			}
		}, orderbook.StopRestoreFailed, "(88.00 now)"},
		{"there is no bid", func(r *restoreRig) {
			r.atSale = func() { r.srv.testSeams.orderPreviewQuote = quoteWith(0, 0, rpc.MarketDataLive) }
		}, orderbook.StopRestoreWaiting, "no current price"},
		{"the price is delayed", func(r *restoreRig) {
			r.atSale = func() { r.srv.testSeams.orderPreviewQuote = quoteWith(99.9, 99.9, "delayed") }
		}, orderbook.StopRestoreWaiting, "no current price"},
		{"the broker refuses the stop", func(r *restoreRig) { r.stopAnswer = "Inactive" }, orderbook.StopRestoreFailed, "the broker refused the stop Canary sent"},
		{"the stop may have left", func(r *restoreRig) {
			r.stopErr = ibkrlib.WithSendDisposition(errors.New("synthetic: broken off"), ibkrlib.SendDispositionMayHaveWritten)
		}, orderbook.StopRestoreAttempted, "may or may not have reached the broker"},
		{"the stop never left", func(r *restoreRig) { r.stopErr = r.saleErr }, orderbook.StopRestoreFailed, "never reached the broker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRestoreRig(t)
			tc.setup(r)
			told := r.sell(t)
			tried := len(r.stops)
			for range 3 {
				r.srv.runStopRestores(t.Context())
			}
			rec := r.record(t)
			reached := strings.Contains(tc.why, " now)") || strings.Contains(tc.why, "no current price")
			if len(r.stops) != tried || tried > 1 || reached && tried != 0 || rec.State != tc.state {
				t.Errorf("%d stops sent, then %d; record %s", tried, len(r.stops), rec.State)
			}
			for _, want := range []string{"70 shares of SYW are unprotected", "ord-prot at 90.00", tc.why} {
				if !strings.Contains(told, want) || !strings.Contains(rec.Report, want) {
					t.Errorf("want %q in what is told:\n%s\n%s", want, told, rec.Report)
				}
			}
		})
	}
}

// quoteWith is a quote with this bid, last trade and origin.
func quoteWith(bid, last float64, origin string) func(context.Context, rpc.ContractParams, time.Duration) (rpc.OrderQuoteSnapshot, error) {
	return func(context.Context, rpc.ContractParams, time.Duration) (rpc.OrderQuoteSnapshot, error) {
		q := rpc.OrderQuoteSnapshot{DataType: origin, QuoteQuality: "firm"}
		if bid > 0 {
			q.Bid, q.Ask, q.Last = &bid, new(bid+0.2), &last
		}
		return q, nil
	}
}

// What another sale already offers, or what is no longer held, needs no stop.
func TestOnlyUncoveredSharesGetTheirStopBack(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		held float64
		hand float64
		want int
	}{{"part is sold by hand", 70, 50, 20}, {"all is sold by hand", 70, 70, 0}, {"part is gone", 25, 0, 25}, {"nothing is held", 0, 0, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRestoreRig(t)
			line := closeLinkContract(false)
			r.atSale = func() {
				r.set(tc.held, 0)
				if tc.hand > 0 {
					r.hand = append(r.hand, ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: -5, PermID: 77, ClientID: 0, ClientIDPresent: true, Account: "DU1234567", Symbol: line.Symbol,
						SecType: line.SecType, ConID: line.ConID, Currency: line.Currency, Action: rpc.OrderActionSell, OrderType: rpc.OrderTypeLMT, TotalQuantity: tc.hand, Remaining: tc.hand, Status: "Submitted"})
				}
			}
			told := r.sell(t)
			got := 0
			for _, o := range r.stops {
				got += o.TotalQty
			}
			if got != tc.want || strings.Contains(told, "unprotected") {
				t.Errorf("stops for %d, want %d; told %s", got, tc.want, told)
			}
		})
	}
}

// The record is what the next daemon starts from, so a sale whose stop cannot
// be recorded changes nothing.
func TestASaleIsRefusedWhenItsStopCannotBeRecorded(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t)
	token := r.previewSell(t, 70)
	if _, _, err := r.srv.coreStore.CompareAndSwapStateDocumentWithEvents(t.Context(), corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: stopRestoreKind, JSON: []byte(`{"version":9}`)},
		[]corestore.EventInput{{ScopeKey: stateio.DaemonStateScope, EventKey: "synthetic", Type: "synthetic", Action: coreEventActionUpdate, Origin: rpc.OrderOriginAgent, OccurredAt: r.clock(), PayloadJSON: []byte(`{}`)}}); err != nil {
		t.Fatal(err)
	}
	_, err := r.place(t, token)
	if err == nil || !strings.Contains(err.Error(), "cannot record its own stop") || len(r.sent()) != 0 {
		t.Fatalf("err %v, sent %v", err, r.sent())
	}
	if view := r.stopView(t); !view.Open || view.Quantity != 70 {
		t.Fatalf("the stop: %+v", view)
	}
}

// A record that waits is settled only where it belongs, and only on its day.
func TestAWaitingStopEndsWithItsDayAndKeepsItsConnection(t *testing.T) {
	t.Parallel()
	waiting := func(t *testing.T) *restoreRig {
		r := newRestoreRig(t)
		executions := r.srv.engines.tradeProposals.executionsForTest
		r.srv.engines.tradeProposals.executionsForTest = func(context.Context) (ibkrlib.ExecutionsSnapshot, error) {
			return ibkrlib.ExecutionsSnapshot{}, errors.New("synthetic: no answer")
		}
		r.sell(t)
		r.srv.engines.tradeProposals.executionsForTest = executions
		return r
	}
	change := func(t *testing.T, r *restoreRig, edit func(*orderbook.StopRestore)) orderbook.StopRestore {
		rec := r.record(t)
		edit(&rec)
		if err := r.srv.saveStopRestores(t.Context(), rec); err != nil {
			t.Fatal(err)
		}
		r.srv.runStopRestores(t.Context())
		return r.record(t)
	}
	for _, tc := range []struct {
		name  string
		edit  func(*orderbook.StopRestore)
		stops int
		state string
		why   string
	}{
		{"as it is", func(*orderbook.StopRestore) {}, 1, orderbook.StopRestoreDone, ""},
		{"another client ID", func(r *orderbook.StopRestore) { r.ClientID++ }, 0, orderbook.StopRestoreWaiting, "another client ID"},
		{"another account", func(r *orderbook.StopRestore) { r.Account = "DU7654321" }, 0, orderbook.StopRestoreWaiting, "executions"},
		{"another day", func(r *orderbook.StopRestore) { r.At = r.At.AddDate(0, 0, -1) }, 0, orderbook.StopRestoreFailed, "the day of the sale is over"},
		{"a fixed stop attached to a purchase", func(r *orderbook.StopRestore) { r.Stop.OrderType, r.Stop.Trail, r.Stop.FixedStopPrice = "STP", nil, 90 }, 0, orderbook.StopRestoreFailed, "the fixed stop attached to a purchase"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := waiting(t)
			rec := change(t, r, tc.edit)
			if len(r.stops) != tc.stops || rec.State != tc.state || !strings.Contains(rec.Report, tc.why) {
				t.Errorf("%d stops, record %s: %s", len(r.stops), rec.State, rec.Report)
			}
		})
	}
}

// The guard's origin places only the one stop a restore has reviewed, and
// grows only the one it was granted.
func TestTheGuardsOriginPlacesOnlyAReviewedStop(t *testing.T) {
	t.Parallel()
	r := newRestoreRig(t)
	token := r.previewSell(t, 70)
	if _, err := r.srv.placeOrder(t.Context(), rpc.OrderPlaceParams{PreviewToken: token, Origin: rpc.OrderOriginDaemonProtectiveGuard}); err == nil || !strings.Contains(err.Error(), "trading disabled") {
		t.Fatalf("a sale under the guard's origin: %v", err)
	}
	other := protectiveStopGuardWriteGrant{Kind: protectiveStopGuardRestore, PlaceTokenID: "another token"}
	r.srv.brokerWrites.protectiveStopGuardGrant.Store(&other)
	if _, err := r.srv.placeOrder(t.Context(), rpc.OrderPlaceParams{PreviewToken: token, Origin: rpc.OrderOriginDaemonProtectiveGuard}); err == nil || !strings.Contains(err.Error(), "no grant to place this order") {
		t.Fatalf("a sale under the grant for another order: %v", err)
	}
	if len(r.sent()) != 0 {
		t.Fatalf("sent %v", r.sent())
	}
	view := r.stopView(t)
	view.Remaining, view.Quantity = 20, 20
	trail := orderbook.CloneTrailSpec(view.Trail)
	draft := rpc.OrderDraft{Action: rpc.OrderActionSell, Quantity: 70, OrderType: view.OrderType, Trail: trail, TIF: view.TIF, Contract: closeLinkContract(false)}
	if err := r.srv.validateModifyDraft(view, draft); err == nil {
		t.Error("a stop grew without a grant")
	}
	grant := protectiveStopGuardWriteGrant{Kind: protectiveStopGuardRestore, OrderRef: view.OrderRef, ReservedOrderID: view.ReservedOrderID, Quantity: 70, Trail: trail, Filled: view.Filled}
	r.srv.brokerWrites.protectiveStopGuardGrant.Store(&grant)
	defer r.srv.brokerWrites.protectiveStopGuardGrant.Store(nil)
	if err := r.srv.validateProtectiveModifyQuantity(view, draft, 60); err == nil {
		t.Error("a restored stop may sell more than is held")
	}
	if err := r.srv.validateProtectiveModifyQuantity(view, draft, 70); err != nil {
		t.Errorf("the granted growth: %v", err)
	}
	looser := draft
	looser.Trail = orderbook.CloneTrailSpec(trail)
	looser.Trail.InitialStopPrice--
	if err := r.srv.validateModifyDraft(view, looser); err == nil {
		t.Error("a restored stop came back looser")
	}
	if slices.Contains(r.sent(), "place 1003") {
		t.Error("something was placed")
	}
}

// One record stands for a stop shrunk for two sales. That one of them sold
// does not settle it while the other failed and shares are left without it.
func TestAStopShrunkForTwoSalesIsNotSettledByOneFill(t *testing.T) {
	t.Parallel()
	for _, rejectedLast := range []bool{true, false} {
		r := newRestoreRig(t)
		r.set(40, 20) // 70 were held, 30 are sold, and the stop is down to 20
		stop := r.stopView(t)
		shrunk := orderbook.OrderJournalEventFromView(stop, orderbook.OrderJournalEventBrokerAcknowledged, r.now)
		shrunk.Quantity, shrunk.Remaining, shrunk.Status, shrunk.SendState = 20, 20, "Submitted", orderbook.OrderSendStateBrokerAcknowledged
		events := []orderbook.OrderJournalEvent{shrunk}
		sale := func(token string, id int, quantity float64, status string, filled float64) {
			for _, kind := range []string{orderbook.OrderJournalEventPreviewed, orderbook.OrderJournalEventSendAttempted, orderbook.OrderJournalEventStatusUpdated} {
				ev := shrunk
				ev.Type, ev.OrderRef, ev.PreviewTokenID, ev.ReservedOrderID, ev.PermID, ev.ActionKind = kind, "ord-"+token, token, id, 0, corestore.ActionPlace
				ev.OrderType, ev.Trail, ev.TIF, ev.Quantity, ev.Remaining = rpc.OrderTypeLMT, nil, rpc.OrderTIFDay, quantity, quantity
				ev.Status, ev.SendState = "", ""
				if kind == orderbook.OrderJournalEventStatusUpdated {
					ev.Status, ev.SendState, ev.Filled, ev.Remaining = status, orderbook.OrderSendStateTerminal, filled, quantity-filled
				}
				events = append(events, ev)
			}
		}
		if rejectedLast {
			sale("first", 1010, 30, "Filled", 30)
			sale("second", 1011, 20, "Inactive", 0)
		} else {
			sale("second", 1011, 20, "Inactive", 0)
			sale("first", 1010, 30, "Filled", 30)
		}
		for _, ev := range events {
			if err := r.srv.orders.orderJournal.Append(ev); err != nil {
				t.Fatal(err)
			}
		}
		if err := r.srv.saveStopRestores(t.Context(), orderbook.StopRestore{ID: "second:ord-prot", At: r.now, Account: "DU1234567", Mode: rpc.AccountModePaper, ClientID: 31, Held: 70, Left: 20,
			State: orderbook.StopRestoreWaiting, Sale: orderbook.StopRestoreSale{OrderRef: "ord-second", TokenID: "second", Quantity: 20},
			Stop: orderbook.StopTerms{OrderRef: "ord-prot", OrderID: 1002, Contract: closeLinkContract(false), OrderType: rpc.OrderTypeTRAIL, Trail: stop.Trail, TriggerMethod: stop.TriggerMethod, TIF: stop.TIF, Quantity: 70}}); err != nil {
			t.Fatal(err)
		}
		r.srv.runStopRestores(t.Context())
		// The rig's fills have no broker execution behind them, so the restore
		// waits for the position to show them, and says so.
		rec := r.record(t)
		if rec.State != orderbook.StopRestoreWaiting || !strings.Contains(rec.Report, "20 shares of SYW are less protected: Canary shrank its own stop ord-prot at 90.00 to 20") {
			t.Errorf("rejected last %v: record %s: %s", rejectedLast, rec.State, rec.Report)
		}
	}
}
