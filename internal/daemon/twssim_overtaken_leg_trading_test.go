// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/reduction"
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
			d.onWireOnce(review.Legs...)
			d.sim.HoldPortfolioRows(false)
			d.waitFor("the overtaken leg's fill", 10*time.Second, func() bool {
				return d.status(res.Legs[1].OrderRef).Order.Status == "Filled"
			})
			if again := d.submitSettled("another", review.Legs[1]).Legs[0]; again.Placed || len(again.Blockers) == 0 {
				t.Errorf("the reviewed token once more: %+v", again)
			}
			d.onWireOnce(review.Legs...)
		})
	}
}

// onWireOnce is onWire for legs that went out in any order.
func (d *simDesk) onWireOnce(legs ...rpc.TradeProposalReduceLeg) {
	d.t.Helper()
	var sent []int
	for _, o := range d.realPlaces() {
		sent = append(sent, o.ConID)
	}
	sorted := slices.Clone(legs)
	slices.SortStableFunc(sorted, func(a, b rpc.TradeProposalReduceLeg) int {
		return slices.Index(sent, a.ConID) - slices.Index(sent, b.ConID)
	})
	d.onWire(sorted...)
}

// OL2. Legs overtaken again and again wait for the others and have another
// turn each round. They go out once, at their reviewed terms.
func TestSimulatedTWSLegsOvertakenAgainHaveAnotherTurn(t *testing.T) {
	for _, way := range []string{byFrontier, byPortfolio} {
		t.Run(way, func(t *testing.T) {
			d, review := reviewedBasket(t)
			d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold})
			d.beforeSend(func(n int) {
				if n >= 2 && n <= 5 {
					d.overtake(way, review.Legs[0])
				}
			})
			res := d.submitReviewed("basket", review.Legs...)
			for i, leg := range res.Legs {
				if !leg.Placed || i > 0 && leg.SentOn != rpc.ReduceSentOnRecheck {
					t.Errorf("leg %d: placed %v on %q, blockers %+v", i, leg.Placed, leg.SentOn, leg.Blockers)
				}
			}
			if m := res.Legs[1].Message; !strings.Contains(m, "sent on try") {
				t.Errorf("the leg does not say how often it was tried: %q", m)
			}
			d.onWireOnce(review.Legs...)
		})
	}
}

// OL7. Reports that say nothing new about an order overtake every try, and
// nothing fills. The round that brings nothing on is the last one: the leg is
// refused as overtaken long before the basket's time is up.
func TestSimulatedTWSRoundsEndWhenNothingMoves(t *testing.T) {
	d, review := reviewedBasket(t)
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold})
	tries := 0
	d.beforeSend(func(n int) {
		if n == 1 {
			return
		}
		tries++
		c := d.srv.gatewayConnectorForTest()
		was := c.OrderLifecycleGeneration()
		d.sim.Churn(1)
		d.waitFor("the repeated report", 10*time.Second, func() bool { return c.OrderLifecycleGeneration() > was })
	})
	res := d.submitReviewed("basket", review.Legs...)
	for _, leg := range res.Legs[1:] {
		legRefused(t, leg, "recheck_overtaken", "nothing was sent for it")
	}
	if tries != 4 {
		t.Errorf("%d tries of two legs, want the review's turn and one round", tries)
	}
	d.onWire(review.Legs[0])
}

// OL8. The basket's time and the review's expiry end a leg between two rounds,
// and it says that it was overtaken and not sent.
func TestSimulatedTWSTimeEndsTheRounds(t *testing.T) {
	d, review := reviewedBasket(t)
	d.beforeSend(func(int) { d.overtake(byPortfolio, rpc.TradeProposalReduceLeg{}) })
	for _, tc := range []struct {
		leg         int
		code, words string
	}{{1, "basket_time_up", "overtook this leg (tried 2 times) and the basket's time ran out"}, {2, "token_expired", "other fills overtook this leg, and the review expired"}} {
		legs := []reduceTokenOutcome{d.movedLeg(review.Legs[tc.leg])}
		rounds := 0
		d.srv.reduceOvertakenRounds([]int{0}, legs, func(leg reduceTokenOutcome) reduceTokenOutcome {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if rounds++; rounds == 2 && tc.code == "token_expired" {
				leg.payload.ExpiresAt = d.srv.reduceClock()
			} else if rounds == 2 {
				cancel()
			}
			return d.srv.reduceRecheckLeg(ctx, leg, 0, rpc.OrderOriginAgent, nil)
		})
		legRefused(t, reduceLegFromTokenOutcome(legs[0]), tc.code, tc.words)
		if rounds != 2 {
			t.Errorf("%s: %d rounds, want 2", tc.code, rounds)
		}
	}
	d.onWire()
}

// OL9. A try is refused at the wire and believed unsent, and then the broker
// speaks of its order after all: while the next try is under review, just
// before that one's first byte, or by a fill alone. The leg ends as unclear and
// no second order is ever sent for it.
func TestSimulatedTWSALateAcknowledgementEndsTheLeg(t *testing.T) {
	for _, when := range []string{"during the next review", "before the next first byte", "as a fill alone"} {
		t.Run(when, func(t *testing.T) {
			d, review := reviewedBasket(t)
			d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold})
			speak := func() {
				views, _, err := d.srv.loadOrderViews()
				if err != nil {
					t.Error(err)
				}
				i := slices.IndexFunc(views, func(v rpc.OrderView) bool {
					return v.ConID == review.Legs[1].ConID && v.ReservedOrderID > 0 && !v.Open
				})
				if i < 0 {
					t.Error("no refused try in the journal")
					return
				}
				c := d.srv.gatewayConnectorForTest()
				was := c.OrderLifecycleGeneration()
				d.sim.SpeakOfOrder(twssim.PlaceOrder{OrderID: views[i].ReservedOrderID, ClientID: 15, ConID: views[i].ConID, Symbol: views[i].Symbol, SecType: "STK", Exchange: "SMART", Currency: "USD", Action: "SELL",
					Quantity: views[i].Quantity, OrderType: "LMT", LimitPrice: views[i].LimitPrice, TIF: "DAY", OrderRef: views[i].OrderRef}, when == "as a fill alone")
				d.waitFor("the late word", 10*time.Second, func() bool { return c.OrderLifecycleGeneration() > was })
			}
			d.beforeSend(func(n int) {
				switch {
				case n == 2:
					d.overtake(byPortfolio, rpc.TradeProposalReduceLeg{})
					if when != "before the next first byte" {
						d.sim.BeforeNextWhatIfAnswer(speak)
					}
				case n == 3 && when == "before the next first byte":
					speak()
				}
			})
			// Alone in its basket, so that every later send is this leg's.
			first := d.submitReviewed("first", review.Legs[0])
			leg := d.submitReviewed("basket", review.Legs[1]).Legs[0]
			if !first.Legs[0].Placed || leg.Placed || len(leg.Blockers) == 0 || leg.Blockers[0].Code != "submit_unclear" {
				t.Errorf("placed %v on %q, blockers %+v; want it unclear", leg.Placed, leg.SentOn, leg.Blockers)
			}
			d.onWire(review.Legs[0])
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

// stoppedBasket is a reviewed basket of three stocks whose first line, 100
// SYNA, has stops of Canary's own of these sizes; protected is what they sell.
func stoppedBasket(t *testing.T, sizes ...int) (d *simDesk, review rpc.TradeProposalReducePortfolioResult, protected func() float64) {
	t.Helper()
	d = basketDesk(t, 2)
	amount := 2.5
	var stops []rpc.OrderPlaceResult
	for _, qty := range sizes {
		stop := d.previewPlace(rpc.OrderPreviewParams{Action: "SELL", Contract: synaContract, Quantity: qty, OrderType: rpc.OrderTypeTRAIL, TIF: "GTC",
			Trail: &rpc.OrderTrailSpec{OffsetType: "amount", TrailingAmount: &amount, InitialStopPrice: 47}})
		d.waitStatus(stop.OrderRef, func(v rpc.OrderView) bool {
			return v.Open && v.SendState == orderbook.OrderSendStateBrokerAcknowledged
		})
		stops = append(stops, stop)
	}
	review, rerr := dispatchJSON[rpc.TradeProposalReducePortfolioResult](t, d.srv, rpc.MethodTradeProposalsReducePortfolioPreview, rpc.TradeProposalReducePortfolioParams{Percent: 50, Mode: rpc.ReduceModeLongs, AdaptivePriority: "Normal", Origin: rpc.OrderOriginAgent})
	if rerr != nil || review.EligibleCount != 3 || review.Legs[0].ConID != planSYNA {
		t.Fatalf("basket review: %+v %+v", rerr, review.Legs)
	}
	return d, review, func() (n float64) {
		for _, stop := range stops {
			if o := brokerOrder(t, d.sim, stop.ReservedOrderID); o.Working() {
				n += o.Quantity
			}
		}
		return n
	}
}

// OL4. The leg has a stop of Canary's own beside it. One stop is joined by the
// sale and stays as it is until the sale fills. Two cannot be joined: they are
// shrunk to what the sale leaves before it is sent, once, however often the leg
// is overtaken after it. The stops then match the rest of the line.
func TestSimulatedTWSAnOvertakenLegAndCanarysOwnStop(t *testing.T) {
	for _, sizes := range [][]int{{100}, {30, 30}} {
		t.Run(fmt.Sprintf("stops %v", sizes), func(t *testing.T) {
			d, review, protected := stoppedBasket(t, sizes...)
			sale := 0
			d.beforeSend(func(int) {
				if len(sizes) == 2 && protected() == 60 {
					return // the stop's own change passes here as well
				}
				if sale++; sale <= 2 {
					d.overtake(byPortfolio, rpc.TradeProposalReduceLeg{})
				}
			})
			leg := d.submitReviewed("basket", review.Legs[0]).Legs[0]
			if !leg.Placed || leg.SentOn != rpc.ReduceSentOnRecheck {
				t.Fatalf("the overtaken leg: placed %v on %q, blockers %+v", leg.Placed, leg.SentOn, leg.Blockers)
			}
			// The stops, the sale, and one change for two stops.
			if frames := len(d.realPlaces()); frames != len(sizes)*2 {
				t.Errorf("%d orders and changes on the wire, want %d", frames, len(sizes)*2)
			}
			d.waitStatus(leg.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" })
			d.waitFor("stops that match the rest of the line", 10*time.Second, func() bool { return protected() == 50 })
		})
	}
}

// OL11. A single reduction beside two stops of Canary's own, which it cannot
// join: one is shrunk to what the sale leaves, and the broker's own answer to
// that does not refuse the sale. Another order's report, or a fill, that
// arrives during the change still does, and the refusal says what the stop is
// now. A sale is placed once it is written, just before the simulator reads it.
func TestSimulatedTWSAReductionGoesOutAfterItsStopWasShrunk(t *testing.T) {
	for _, during := range []string{"nothing else", "a fill elsewhere", "a report on another order"} {
		t.Run(during, func(t *testing.T) {
			d, _, protected := stoppedBasket(t, 30, 30)
			d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold})
			rest := 41.0
			other := d.previewPlace(rpc.OrderPreviewParams{Action: "SELL", Contract: rpc.ContractParams{ConID: basketFirst, Symbol: "SYQA", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Quantity: 2, OrderType: "LMT", LimitPrice: &rest, Strategy: "explicit-limit", TIF: "DAY"})
			d.waitStatus(other.OrderRef, func(v rpc.OrderView) bool { return v.SendState == orderbook.OrderSendStateBrokerAcknowledged })
			d.beforeSend(func(n int) {
				if n != 1 {
					return // the stop's change is the first thing sent
				}
				c := d.srv.gatewayConnectorForTest()
				was := c.OrderLifecycleGeneration()
				switch during {
				case "a fill elsewhere":
					d.sim.HoldPortfolioRows(true)
					if err := d.sim.Fill(other.ReservedOrderID, 1, 0); err != nil {
						t.Error(err)
					}
				case "a report on another order":
					d.sim.SpeakOfOrder(twssim.PlaceOrder{OrderID: 990001, ClientID: 15, ConID: basketFirst + 1, Symbol: "SYQB", SecType: "STK", Exchange: "SMART", Currency: "USD", Action: "BUY", Quantity: 1, OrderType: "LMT", LimitPrice: 30, TIF: "DAY", OrderRef: "synthetic-other"}, false)
				default:
					return
				}
				d.waitFor("the other report", 10*time.Second, func() bool { return c.OrderLifecycleGeneration() > was })
			})
			before := len(d.realPlaces())
			leg := d.srv.reduceLegSubmit(t.Context(), d.heldCandidate(planSYNA, 50), 0, rpc.OrderOriginAgent, "", nil)
			// The stop comes back for a refused sale, unless the broker reports
			// an order of this connection that the journal does not hold: then
			// the sale is not proven unsent.
			want, frames, told := 50.0, 1, "which was not sent"
			switch during {
			case "a fill elsewhere":
				want, frames, told = 60, 2, "Canary put its stop"
			case "a report on another order":
				told = "that the order journal does not hold"
			}
			d.waitFor("the stops that belong there", 30*time.Second, func() bool { return protected() == want && (!leg.Placed || len(d.realPlaces())-before >= 2) })
			if during == "nothing else" {
				if sent := len(d.realPlaces()) - before; !leg.Placed || sent != 2 {
					t.Errorf("placed %v, blockers %+v, %d frames; want the stop's change and the sale", leg.Placed, leg.Blockers, sent)
				}
				return
			}
			if sent := len(d.realPlaces()) - before; leg.Placed || sent != frames || len(leg.Blockers) == 0 || !strings.Contains(leg.Blockers[0].Message, "was shrunk from 30 to 20") || !strings.Contains(leg.Blockers[0].Message, told) {
				t.Errorf("placed %v, blockers %+v, %d frames; want the sale refused and the stop told", leg.Placed, leg.Blockers, sent)
			}
		})
	}
}

// OL12. The same in a reviewed basket: the leg with the two stops comes after a
// fill, is checked again, and goes out on that check.
func TestSimulatedTWSABasketLegGoesOutAfterItsStopWasShrunk(t *testing.T) {
	d, review, protected := stoppedBasket(t, 30, 30)
	res := d.submitReviewed("basket", review.Legs[1], review.Legs[2], review.Legs[0])
	for i, leg := range res.Legs {
		if !leg.Placed {
			t.Errorf("leg %d: %+v", i, leg.Blockers)
		}
	}
	if m := res.Legs[2].Message; strings.Contains(m, "sent on try") {
		t.Errorf("the stop's own answer cost the leg a turn: %q", m)
	}
	d.waitFor("stops that match the rest of the line", 10*time.Second, func() bool { return protected() == 50 })
}

// OL10. A leg whose stop was shrunk for a try that was overtaken, and that is
// then refused for good, gets the stop back and says so.
func TestSimulatedTWSALegThatFinallyStaysSaysItsStopChanged(t *testing.T) {
	d, review, protected := stoppedBasket(t, 30, 30)
	moved := false
	d.beforeSend(func(int) {
		if protected() == 50 && !moved {
			moved = true
			d.overtake(byPortfolio, rpc.TradeProposalReduceLeg{})
			d.sim.Book().SetPosition(planSYNA, 90, 48) // its own line changes
			d.sim.PushAccount()
			d.waitFor("the changed line", 10*time.Second, func() bool {
				return slices.ContainsFunc(d.heldCandidates(), func(c reduction.Candidate) bool { return c.Row.ConID == planSYNA && c.Row.Quantity == 90 })
			})
		}
	})
	leg := d.submitReviewed("basket", review.Legs[0]).Legs[0]
	if leg.Placed || len(leg.Blockers) == 0 || !strings.Contains(leg.Blockers[0].Message, "Canary put its stop") || protected() != 60 {
		t.Errorf("placed %v, blockers %+v, the stops sell %v", leg.Placed, leg.Blockers, protected())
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
// their way. Every overtaken leg has its next turn until it is placed or the
// basket's time is up, and goes out at its reviewed terms, once.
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
			refused[leg.Blockers[0].Code]++
			if leg.Blockers[0].Code != "basket_time_up" {
				t.Errorf("%s: %+v; only the basket's time may leave it out", leg.Symbol, leg.Blockers)
			}
		}
	}
	t.Logf("%d of %d legs placed in %s: %v; refused: %v", len(placed), len(res.Legs), took.Round(100*time.Millisecond), on, refused)
	d.onWireOnce(placed...)
}
