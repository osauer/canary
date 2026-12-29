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
	"github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// reviewedBasket is a desk of three stocks and a reviewed basket that sells
// half of each, 50 SYNA first.
func reviewedBasket(t *testing.T) (*simDesk, rpc.TradeProposalReducePortfolioResult) {
	t.Helper()
	d := basketDesk(t, 2)
	res, rerr := dispatchJSON[rpc.TradeProposalReducePortfolioResult](t, d.srv, rpc.MethodTradeProposalsReducePortfolioPreview, rpc.TradeProposalReducePortfolioParams{Percent: 50, Mode: rpc.ReduceModeLongs, AdaptivePriority: "Normal", Origin: rpc.OrderOriginAgent})
	if rerr != nil || res.EligibleCount != 3 || len(res.Legs) != 3 {
		t.Fatalf("basket review: %+v, %d of 3 legs eligible", rerr, res.EligibleCount)
	}
	return d, res
}

func (d *simDesk) submitReviewed(ref string, legs ...rpc.TradeProposalReduceLeg) rpc.TradeProposalReducePortfolioResult {
	d.t.Helper()
	var tokens []string
	for _, leg := range legs {
		tokens = append(tokens, leg.PreviewToken)
	}
	res, rerr := dispatchJSON[rpc.TradeProposalReducePortfolioResult](d.t, d.srv, rpc.MethodTradeProposalsReducePortfolioSubmit, rpc.TradeProposalReducePortfolioParams{PreviewTokens: tokens, RequestRef: ref, Origin: rpc.OrderOriginAgent})
	if rerr != nil {
		d.t.Fatalf("basket submit: %+v", rerr)
	}
	for _, leg := range res.Legs {
		if leg.Placed {
			d.settleOnTheWire(leg.OrderRef)
		}
	}
	return res
}

// submitSettled submits once the holdings agree with every fill, so that a
// refusal is the leg's own.
func (d *simDesk) submitSettled(ref string, legs ...rpc.TradeProposalReduceLeg) rpc.TradeProposalReducePortfolioResult {
	d.t.Helper()
	d.waitFor("holdings that agree with the fills", 10*time.Second, func() bool { _, err := d.srv.reducePositions(d.t.Context()); return err == nil })
	res := d.submitReviewed(ref, legs...)
	if len(res.Legs) != len(legs) {
		d.t.Fatalf("the basket never reached its legs: %+v", res.Blockers)
	}
	return res
}

func legRefused(t *testing.T, leg rpc.TradeProposalReduceLeg, code, words string) {
	t.Helper()
	if leg.Placed || leg.SentOn != "" || len(leg.Blockers) == 0 || leg.Blockers[0].Code != code || !strings.Contains(leg.Blockers[0].Message, words) {
		t.Errorf("%s: placed %v on %q, blockers %+v; want %s: %s", leg.Symbol, leg.Placed, leg.SentOn, leg.Blockers, code, words)
	}
}

// onWire checks that the orders sent are exactly the given reviewed legs, each
// once and at its reviewed terms.
func (d *simDesk) onWire(legs ...rpc.TradeProposalReduceLeg) {
	d.t.Helper()
	sent := d.realPlaces()
	if len(sent) != len(legs) {
		d.t.Fatalf("%d orders on the wire, want %d: %+v", len(sent), len(legs), sent)
	}
	for i, leg := range legs {
		o, want := sent[i], leg.Terms
		if o.ConID != want.Contract.ConID || o.Action != want.Action || o.Quantity != float64(want.Quantity) || o.OrderType != want.OrderType || o.LimitPrice != want.LimitPrice || o.TIF != want.TIF ||
			o.OutsideRTH || o.AlgoStrategy != want.Algo || o.AlgoParams["adaptivePriority"] != want.AdaptivePriority {
			d.t.Errorf("order %d on the wire %+v, reviewed %+v", i, o, want)
		}
	}
}

// RB1. Three legs are reviewed together and each fills as it is placed. Every
// later leg is checked again and sent at exactly its reviewed terms. The same
// request again answers what it did, and the same tokens under another
// request send nothing.
func TestSimulatedTWSReviewedBasketPlacesEveryLegAtItsTerms(t *testing.T) {
	d, review := reviewedBasket(t)
	res := d.submitReviewed("basket", review.Legs...)
	for i, leg := range res.Legs {
		want := rpc.ReduceSentOnRecheck
		if i == 0 {
			want = rpc.ReduceSentOnReview
		}
		if !leg.Placed || leg.SentOn != want || leg.Terms.LimitPrice != review.Legs[i].Terms.LimitPrice {
			t.Errorf("leg %d: placed %v on %q, blockers %+v; want it placed on the %s", i, leg.Placed, leg.SentOn, leg.Blockers, want)
		}
	}
	d.onWire(review.Legs...)

	if again := d.submitReviewed("basket", review.Legs...); !again.Replayed || len(again.Legs) != 3 || again.Legs[2].OrderRef != res.Legs[2].OrderRef {
		t.Errorf("the same request again: %+v, want the remembered basket", again)
	}
	for _, leg := range d.submitSettled("another", review.Legs...).Legs {
		legRefused(t, leg, "submit_failed", "changed after preview")
	}
	// Even with every line bought back to what was reviewed, a token whose leg
	// was sent, or checked again, starts nothing.
	for _, leg := range review.Legs {
		d.sim.Book().SetPosition(leg.ConID, leg.PositionQuantity, 40)
	}
	d.sim.PushAccount()
	for _, leg := range d.submitSettled("bought back", review.Legs...).Legs {
		legRefused(t, leg, "token_consumed", "already used")
	}
	d.onWire(review.Legs...)
}

// RB2. While the orders only rest, every leg goes on its own reviewed token.
func TestSimulatedTWSReviewedBasketOfRestingOrdersNeedsNoRecheck(t *testing.T) {
	d, review := reviewedBasket(t)
	for range review.Legs {
		d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold})
	}
	for i, leg := range d.submitReviewed("basket", review.Legs...).Legs {
		if !leg.Placed || leg.SentOn != rpc.ReduceSentOnReview {
			t.Errorf("leg %d: placed %v on %q, blockers %+v", i, leg.Placed, leg.SentOn, leg.Blockers)
		}
	}
	d.onWire(review.Legs...)
}

// RB3. What stops one leg of the basket and no other: a market already beyond
// its reviewed limit, a hand order that changed its own line, and a broker
// that refuses it when it is asked again. No second try sends it.
func TestSimulatedTWSReviewedLegThatNoLongerStandsIsNotSent(t *testing.T) {
	const second = basketFirst
	for _, tc := range []struct {
		name, code, words string
		again             string // the refusal of the same token once more
		before            func(*testing.T, *simDesk)
	}{
		{"the market is beyond the limit", "beyond_worst_price", "below the reviewed worst price", "beyond_worst_price", func(_ *testing.T, d *simDesk) { d.sim.MovePrice(second, 30) }},
		{"the line was sold down by hand", "submit_failed", "portfolio risk authority changed", "submit_failed", func(t *testing.T, d *simDesk) {
			id, err := d.sim.AddOutsideOrder(second, "SELL", 1, 39)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.sim.Fill(id, 0, 0); err != nil {
				t.Fatal(err)
			}
			d.waitFor("the hand sale in the holdings", 10*time.Second, func() bool {
				for _, c := range d.heldCandidates() {
					if c.Row.ConID == second {
						return c.Row.Quantity == 3
					}
				}
				return false
			})
		}},
		{"the broker refuses the fresh WhatIf", "preview_not_submit_eligible", "", "token_consumed", func(_ *testing.T, d *simDesk) {
			d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultWhatIfReject, Message: "Order rejected - reason: synthetic margin refusal"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, review := reviewedBasket(t)
			tc.before(t, d)
			res := d.submitReviewed("basket", review.Legs...)
			if !res.Legs[0].Placed || !res.Legs[2].Placed {
				t.Errorf("the other legs: %+v and %+v", res.Legs[0].Blockers, res.Legs[2].Blockers)
			}
			legRefused(t, res.Legs[1], tc.code, tc.words)
			d.onWire(review.Legs[0], review.Legs[2])
			legRefused(t, d.submitSettled("again", review.Legs[1]).Legs[0], tc.again, "")
			d.onWire(review.Legs[0], review.Legs[2])
		})
	}
}

// RB4. A freeze set while a leg is checked again stops it and every later one.
func TestSimulatedTWSFreezeStopsAReviewedBasket(t *testing.T) {
	d, review := reviewedBasket(t)
	d.sim.BeforeNextWhatIfAnswer(func() { d.planFreeze(true) })
	res := d.submitReviewed("basket", review.Legs...)
	legRefused(t, res.Legs[1], "recheck_refused", "trading controls changed")
	if leg := res.Legs[2]; leg.Placed || len(leg.Blockers) == 0 || !strings.Contains(leg.Blockers[0].Message, "frozen") {
		t.Errorf("the leg after the freeze: placed %v, blockers %+v", leg.Placed, leg.Blockers)
	}
	d.onWire(review.Legs[0])
}

// RB5. A fill elsewhere during a leg's check overtakes it: it waits for the
// other legs and goes out on a check of its own after them.
func TestSimulatedTWSALegOvertakenDuringItsRecheckGoesLast(t *testing.T) {
	d, review := reviewedBasket(t)
	d.sim.BeforeNextWhatIfAnswer(func() {
		d.sim.Book().SetPosition(900002, 1, 120)
		d.sim.PushAccount()
	})
	res := d.submitReviewed("basket", review.Legs...)
	for i, leg := range res.Legs {
		if !leg.Placed {
			t.Errorf("leg %d: %+v", i, leg.Blockers)
		}
	}
	d.onWire(review.Legs[0], review.Legs[2], review.Legs[1])
}

// movedLeg is the outcome of a reviewed leg whose token another line's fill
// has overtaken, as the basket hands it to its recheck.
func (d *simDesk) movedLeg(leg rpc.TradeProposalReduceLeg) reduceTokenOutcome {
	d.t.Helper()
	payload, blockers := d.srv.reduceVerifyToken(leg.PreviewToken)
	if len(blockers) > 0 {
		d.t.Fatalf("the reviewed token: %+v", blockers)
	}
	return reduceTokenOutcome{payload: payload, verified: true, tokenID: payload.TokenID, moved: true}
}

// RB6. The recheck starts nothing for a review that has expired: no WhatIf and
// no order. One whose reviewed draft a fresh preview does not reproduce is
// refused before anything is sent, here a draft altered to open a position.
func TestSimulatedTWSARecheckNeedsAStandingReviewAndTheSameDraft(t *testing.T) {
	d, review := reviewedBasket(t)
	late := d.movedLeg(review.Legs[1])
	late.payload.ExpiresAt = d.srv.reduceClock()
	frames := len(d.allPlaces())
	legRefused(t, reduceLegFromTokenOutcome(d.srv.reduceRecheckLeg(t.Context(), late, 0, rpc.OrderOriginAgent, nil)), "token_expired", "expired before this leg's turn")
	if n := len(d.allPlaces()); n != frames {
		t.Errorf("an expired review sent %d frames", n-frames)
	}
	altered := d.movedLeg(review.Legs[2])
	altered.payload.Draft.OpenClose = "O"
	legRefused(t, reduceLegFromTokenOutcome(d.srv.reduceRecheckLeg(t.Context(), altered, 0, rpc.OrderOriginAgent, nil)), "recheck_changed", "the order's OpenClose changed")
	d.onWire()
}

// RB7. A leg whose send is unclear may be at the broker, on its reviewed token
// or after its recheck: it says so, the same request answers the remembered
// basket, and nothing checks or sends it again.
func TestSimulatedTWSAnUnclearSendIsNeverRepeated(t *testing.T) {
	d, review := reviewedBasket(t)
	sends := 0
	// The seam stands in for the socket write alone; it does not move the
	// portfolio, so the rechecked leg is handed over as the basket would.
	d.srv.testSeams.orderPlaceBroker = func(context.Context, *ibkr.Contract, *ibkr.RawOrder) error {
		sends++
		return ibkr.WithSendDisposition(errors.New("the connection was cut during the send"), ibkr.SendDispositionMayHaveWritten)
	}
	unclear := func(leg rpc.TradeProposalReduceLeg, on string) {
		t.Helper()
		if leg.Placed || leg.SentOn != on || len(leg.Blockers) == 0 || leg.Blockers[0].Code != "submit_unclear" {
			t.Errorf("an unclear send: placed %v on %q, blockers %+v; want it unclear on the %s", leg.Placed, leg.SentOn, leg.Blockers, on)
		}
	}
	recheck := func() rpc.TradeProposalReduceLeg {
		return reduceLegFromTokenOutcome(d.srv.reduceRecheckLeg(t.Context(), d.movedLeg(review.Legs[2]), 0, rpc.OrderOriginAgent, nil))
	}
	unclear(d.submitReviewed("basket", review.Legs[1]).Legs[0], rpc.ReduceSentOnReview)
	unclear(recheck(), rpc.ReduceSentOnRecheck)

	frames := len(d.allPlaces())
	again := d.submitReviewed("basket", review.Legs[1])
	if !again.Replayed {
		t.Errorf("the same request was carried out again: %+v", again)
	}
	unclear(again.Legs[0], rpc.ReduceSentOnReview)
	legRefused(t, d.submitSettled("another", review.Legs[1]).Legs[0], "token_consumed", "already used")
	legRefused(t, recheck(), "token_consumed", "already used")
	if more := len(d.allPlaces()) - frames; sends != 2 || more != 0 {
		t.Errorf("%d sends and %d more WhatIfs, want the 2 unclear sends and none", sends, more)
	}
}
