// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// The ways a fill elsewhere overtakes a leg between the binding of its token
// and its first byte.
const (
	byFrontier  = "the first leg fills and the holdings lag it"
	byPortfolio = "another line of the portfolio changes"
)

// overtake lets one of those fills arrive now and returns once the daemon has
// it. first is the leg that works.
func (d *simDesk) overtake(way string, first rpc.TradeProposalReduceLeg) {
	d.t.Helper()
	c := d.srv.gatewayConnectorForTest()
	orders, portfolio := c.OrderLifecycleGeneration(), c.PortfolioProjectionGeneration()
	switch way {
	case byFrontier:
		d.sim.HoldPortfolioRows(true)
		for _, o := range d.sim.Book().Orders() {
			if o.ConID == first.ConID && o.Working() {
				if err := d.sim.Fill(o.OrderID, 1, 0); err != nil {
					d.t.Error(err)
				}
			}
		}
		d.waitFor("the fill", 10*time.Second, func() bool { return c.OrderLifecycleGeneration() >= orders+3 })
		if c.PortfolioProjectionGeneration() != portfolio {
			d.t.Error("the holdings did not lag the fill")
		}
	case byPortfolio:
		held, _ := d.sim.Book().Position(900002)
		d.sim.Book().SetPosition(900002, held.Quantity+1, 120)
		d.sim.PushAccount()
		d.waitFor("the changed line", 10*time.Second, func() bool { return c.PortfolioProjectionGeneration() > portfolio })
	}
}

// beforeSend runs hook ahead of the n-th order the daemon hands to the wire
// from now on, after its token is spent and before its last checks.
func (d *simDesk) beforeSend(hook func(n int)) {
	n := 0
	d.srv.testSeams.orderWriteBeforeBrokerSend = func() { n++; hook(n) }
}

// OL1. A fill elsewhere reaches the daemon after the second leg's token bound
// and before its first byte, at either of the two last checks. That order never
// reached the broker, so the leg is checked again and sent once, at its
// reviewed terms, and its reviewed token starts nothing more.
func TestSimulatedTWSReviewedLegOvertakenBeforeItsSendIsCheckedAgain(t *testing.T) {
	for _, way := range []string{byFrontier, byPortfolio} {
		t.Run(way, func(t *testing.T) {
			d, review := reviewedBasket(t)
			d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold})
			d.beforeSend(func(n int) {
				if n == 2 {
					d.overtake(way, review.Legs[0])
				}
			})
			res := d.submitReviewed("basket", review.Legs...)
			d.srv.testSeams.orderWriteBeforeBrokerSend = nil
			if leg := res.Legs[1]; !leg.Placed || leg.SentOn != rpc.ReduceSentOnRecheck {
				t.Errorf("the overtaken leg: placed %v on %q, blockers %+v; want it placed on the recheck", leg.Placed, leg.SentOn, leg.Blockers)
			}
			if !res.Legs[0].Placed || !res.Legs[2].Placed {
				t.Errorf("the other legs: %+v and %+v", res.Legs[0].Blockers, res.Legs[2].Blockers)
			}
			d.onWire(review.Legs...)
			d.sim.HoldPortfolioRows(false)
			d.waitFor("the overtaken leg's fill", 10*time.Second, func() bool {
				return d.status(res.Legs[1].OrderRef).Order.Status == "Filled"
			})
			if again := d.submitSettled("another", review.Legs[1]).Legs[0]; again.Placed || len(again.Blockers) == 0 {
				t.Errorf("the reviewed token once more: %+v", again)
			}
			d.onWire(review.Legs...)
		})
	}
}

// OL2. The same during the recheck: the leg is refused, checked once and never
// sent, and the leg after it goes on.
func TestSimulatedTWSALegOvertakenAgainAtItsSendIsRefused(t *testing.T) {
	for _, way := range []string{byFrontier, byPortfolio} {
		t.Run(way, func(t *testing.T) {
			d, review := reviewedBasket(t)
			d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold})
			d.beforeSend(func(n int) {
				if n == 2 || n == 3 {
					d.overtake(way, review.Legs[0])
				}
			})
			res := d.submitReviewed("basket", review.Legs...)
			legRefused(t, res.Legs[1], "recheck_overtaken", "another fill changed the portfolio")
			if !res.Legs[2].Placed {
				t.Errorf("the leg after it: %+v", res.Legs[2].Blockers)
			}
			d.onWire(review.Legs[0], review.Legs[2])
		})
	}
}

// OL3. Only proof that nothing reached the broker allows the recheck. A send
// that may have written, or one the journal does not confirm as unsent, stays
// unclear and is never repeated, whatever refused it; and an order refused at
// the wire for another cause is not checked again.
func TestSimulatedTWSOnlyAProvenUnsentLegIsCheckedAgain(t *testing.T) {
	moved := &portfolioMovedError{err: errors.New("synthetic: the portfolio moved")}
	for _, tc := range []struct {
		name, code string
		err        error
		reported   bool // the broker's answer to the order is in the journal
	}{
		{"it may have written", "submit_unclear", ibkr.WithSendDisposition(moved, ibkr.SendDispositionMayHaveWritten), false},
		{"nothing says", "submit_unclear", moved, false},
		{"the journal disagrees", "submit_unclear", ibkr.WithSendDisposition(moved, ibkr.SendDispositionDefinitelyUnsent), true},
		{"another cause", "submit_failed", ibkr.WithSendDisposition(errors.New("synthetic: refused"), ibkr.SendDispositionDefinitelyUnsent), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, review := reviewedBasket(t)
			sends := 0
			d.srv.testSeams.orderPlaceBroker = func(_ context.Context, _ *ibkr.Contract, o *ibkr.RawOrder) error {
				sends++
				if tc.reported {
					views, _, err := d.srv.loadOrderViews()
					if err != nil {
						t.Error(err)
					}
					for _, v := range views {
						if v.ReservedOrderID == o.OrderID {
							ev := orderbook.OrderJournalEventFromView(v, orderbook.OrderJournalEventBrokerAcknowledged, d.srv.orderNow())
							ev.Status = "Submitted"
							if err := d.srv.orders.orderJournal.Append(ev); err != nil {
								t.Error(err)
							}
						}
					}
				}
				return tc.err
			}
			frames := len(d.allPlaces())
			leg := d.submitReviewed("basket", review.Legs[1]).Legs[0]
			if leg.Placed || len(leg.Blockers) == 0 || leg.Blockers[0].Code != tc.code {
				t.Errorf("placed %v on %q, blockers %+v; want %s", leg.Placed, leg.SentOn, leg.Blockers, tc.code)
			}
			if more := len(d.allPlaces()) - frames; sends != 1 || more != 0 {
				t.Errorf("%d sends and %d WhatIfs after it, want one send and no recheck", sends, more)
			}
		})
	}
}

// OL4. The leg has a stop of Canary's own beside it. One stop is joined by the
// sale and stays as it is until the sale fills. Two cannot be joined: they are
// shrunk to what the sale leaves before it is sent. An overtaken leg is sent
// after its recheck and the stops then match the rest of the line; one that is
// overtaken again says that the stop was changed for it.
func TestSimulatedTWSAnOvertakenLegAndCanarysOwnStop(t *testing.T) {
	for _, tc := range []struct {
		stops []int // what each stop on the 100 SYNA sells
		again bool  // overtaken during the recheck too
	}{
		{[]int{100}, false},
		{[]int{100}, true},
		{[]int{30, 30}, false},
		{[]int{30, 30}, true},
	} {
		t.Run(fmt.Sprintf("stops %v, again %v", tc.stops, tc.again), func(t *testing.T) {
			d := basketDesk(t, 2)
			amount := 2.5
			var stops []rpc.OrderPlaceResult
			for _, qty := range tc.stops {
				stop := d.previewPlace(rpc.OrderPreviewParams{Action: "SELL", Contract: synaContract, Quantity: qty, OrderType: rpc.OrderTypeTRAIL, TIF: "GTC",
					Trail: &rpc.OrderTrailSpec{OffsetType: "amount", TrailingAmount: &amount, InitialStopPrice: 47}})
				d.waitStatus(stop.OrderRef, func(v rpc.OrderView) bool {
					return v.Open && v.SendState == orderbook.OrderSendStateBrokerAcknowledged
				})
				stops = append(stops, stop)
			}
			protected := func() (n float64) {
				for _, stop := range stops {
					if o := brokerOrder(t, d.sim, stop.ReservedOrderID); o.Working() {
						n += o.Quantity
					}
				}
				return n
			}
			review, rerr := dispatchJSON[rpc.TradeProposalReducePortfolioResult](t, d.srv, rpc.MethodTradeProposalsReducePortfolioPreview, rpc.TradeProposalReducePortfolioParams{Percent: 50, Mode: rpc.ReduceModeLongs, AdaptivePriority: "Normal", Origin: rpc.OrderOriginAgent})
			if rerr != nil || review.EligibleCount != 3 || review.Legs[0].ConID != planSYNA {
				t.Fatalf("basket review: %+v %+v", rerr, review.Legs)
			}
			sale := 0
			d.beforeSend(func(int) {
				frames := d.realPlaces()
				if changes := len(frames) - len(tc.stops); protected() > 100 || changes > 1 {
					t.Errorf("%v protected after %d changes", protected(), changes)
				}
				// A stop's change passes here as well; only the sale is overtaken.
				if len(tc.stops) == 2 && protected() == 60 {
					return
				}
				if sale++; sale == 1 || sale == 2 && tc.again {
					d.overtake(byPortfolio, rpc.TradeProposalReduceLeg{})
				}
			})
			leg := d.submitReviewed("basket", review.Legs[0]).Legs[0]
			d.srv.testSeams.orderWriteBeforeBrokerSend = nil
			shrunk := len(tc.stops) == 2
			if tc.again {
				legRefused(t, leg, "recheck_overtaken", "another fill changed the portfolio")
				if told := strings.Contains(leg.Blockers[0].Message, "the holding now has less protection than before"); told != shrunk {
					t.Errorf("the refusal says that the stop was changed: %v, want %v: %s", told, shrunk, leg.Blockers[0].Message)
				}
				if n := protected(); shrunk && n != 50 || !shrunk && n != 100 {
					t.Errorf("the stops sell %v of the 100 still held", n)
				}
				return
			}
			if !leg.Placed || leg.SentOn != rpc.ReduceSentOnRecheck {
				t.Fatalf("the overtaken leg: placed %v on %q, blockers %+v", leg.Placed, leg.SentOn, leg.Blockers)
			}
			d.waitStatus(leg.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" })
			d.waitFor("stops that match the rest of the line", 10*time.Second, func() bool { return protected() == 50 })
		})
	}
}

// OL6. A leg overtaken before its token was spent is sent on its recheck and
// rests, so nothing in the portfolio moves and the reviewed token would still
// bind. It places nothing more, in a basket or on its own.
func TestSimulatedTWSARecheckedLegsReviewedTokenPlacesNothing(t *testing.T) {
	d, review := reviewedBasket(t)
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold})
	leg := reduceLegFromTokenOutcome(d.srv.reduceRecheckLeg(t.Context(), d.movedLeg(review.Legs[1]), 0, rpc.OrderOriginAgent, nil))
	if !leg.Placed {
		t.Fatalf("the recheck: %+v", leg.Blockers)
	}
	legRefused(t, d.submitSettled("another", review.Legs[1]).Legs[0], "token_consumed", "already used")
	if _, rerr := d.place(review.Legs[1].PreviewToken); rerr == nil || !strings.Contains(rerr.Message, "already used") {
		t.Errorf("the reviewed token on its own: %+v", rerr)
	}
	d.onWire(review.Legs[1])
}

// OL5. A reviewed basket of 25 lines whose orders fill one to two seconds
// after they are sent, so that fills keep arriving while later legs are on
// their way. Every order sent is a reviewed leg at its reviewed terms, once; a
// leg that is not sent says why, and no line is sold beyond its leg.
func TestSimulatedTWSReviewedBasketWithFillsUnderWay(t *testing.T) {
	const lines = maxBasketLegs - 1
	d := basketDesk(t, lines)
	review, rerr := dispatchJSON[rpc.TradeProposalReducePortfolioResult](t, d.srv, rpc.MethodTradeProposalsReducePortfolioPreview, rpc.TradeProposalReducePortfolioParams{Percent: 50, Mode: rpc.ReduceModeLongs, AdaptivePriority: "Normal", Origin: rpc.OrderOriginAgent})
	if rerr != nil || review.EligibleCount != maxBasketLegs {
		t.Fatalf("basket review: %+v, %d of %d legs eligible", rerr, review.EligibleCount, maxBasketLegs)
	}
	sent := 0
	d.sim.DelayFills(func() time.Duration {
		sent++
		return time.Duration(1000+(sent*370)%1000) * time.Millisecond
	})
	// A WhatIf takes the broker about 100 ms.
	var slow func()
	slow = func() { time.Sleep(100 * time.Millisecond); d.sim.BeforeNextWhatIfAnswer(slow) }
	d.sim.BeforeNextWhatIfAnswer(slow)

	began := time.Now()
	res := d.submitReviewed("basket", review.Legs...)
	took := time.Since(began)
	var placed []rpc.TradeProposalReduceLeg
	on, refused := map[string]int{}, map[string]int{}
	for i, leg := range res.Legs {
		switch {
		case leg.Placed:
			placed = append(placed, review.Legs[i])
			on[leg.SentOn]++
		case len(leg.Blockers) == 0:
			t.Errorf("%s was not sent and does not say why", leg.Symbol)
		default:
			refused[leg.Blockers[0].Code+": "+leg.Blockers[0].Message]++
		}
	}
	t.Logf("%d of %d legs placed in %s: %v; refused: %v", len(placed), len(res.Legs), took.Round(100*time.Millisecond), on, refused)
	d.onWire(placed...)
}
