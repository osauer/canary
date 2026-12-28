// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/reduction"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

const basketFirst = 920000

// basketDesk holds SYNA and lines further stocks.
func basketDesk(t *testing.T, lines int) *simDesk {
	t.Helper()
	setSessions(t, true)
	book := twssim.Default()
	for i := range lines {
		symbol := fmt.Sprintf("SYQ%c", 'A'+i)
		book.AddInstrument(twssim.Instrument{ConID: basketFirst + i, Symbol: symbol, SecType: "STK", Exchange: "SMART", PrimaryExch: "NYSE", Currency: "USD", LongName: "SYNTHETIC " + symbol, Price: 40, Spread: 0.02})
		book.SetPosition(basketFirst+i, 4, 40)
	}
	d := startSimDesk(t, twssim.Options{Book: book}, true)
	d.waitFor("the whole book", 30*time.Second, func() bool { pos := d.fullBook(); return pos != nil && len(pos.Stocks) == lines+1 })
	return d
}

func (d *simDesk) submitBasket() rpc.TradeProposalReducePortfolioResult {
	d.t.Helper()
	res, rerr := dispatchJSON[rpc.TradeProposalReducePortfolioResult](d.t, d.srv, rpc.MethodTradeProposalsReducePortfolioSubmit, rpc.TradeProposalReducePortfolioParams{Percent: 50, Mode: rpc.ReduceModeLongs, RequestRef: "basket", Origin: rpc.OrderOriginAgent})
	if rerr != nil {
		d.t.Fatalf("basket submit: %+v", rerr)
	}
	return res
}

// BS1. A basket evaluates the Rulebook once for all its legs. Every fill made
// the kept evaluation obsolete, so each leg read the whole book's quotes again
// for its warnings, and 25 legs did not fit the basket's deadline.
func TestSimulatedTWSBasketSubmitEvaluatesTheRulebookOnce(t *testing.T) {
	const lines = 8
	d := basketDesk(t, lines)
	quoted := func(i int) (n int) {
		for _, f := range d.sim.Recorder().Frames() {
			if f.Name == "reqMktData" && (slices.Contains(f.Fields, strconv.Itoa(basketFirst+i)) || slices.Contains(f.Fields, fmt.Sprintf("SYQ%c", 'A'+i))) {
				n++
			}
		}
		return n
	}
	before := make([]int, lines)
	for i := range before {
		before[i] = quoted(i)
	}
	res := d.submitBasket()
	if placed := len(d.realPlaces()); placed != lines+1 {
		t.Fatalf("%d of %d legs were placed: %+v", placed, lines+1, res.Legs)
	}
	// Each line is quoted twice for its leg's review and send, once for the
	// basket's positions list and once for the Rulebook. The daemon's other
	// readers add a few on single lines, so the whole book is counted; an
	// evaluation for every leg makes twelve a line.
	total := 0
	for i := range before {
		total += quoted(i) - before[i]
	}
	t.Logf("%d quotes of %d lines", total, lines)
	if total < 2*lines || total > 8*lines {
		t.Errorf("%d lines were quoted %d times for a basket that sells each once", lines, total)
	}
}

// BS2. A freeze stops the basket at the leg it reaches, though the legs share
// a Rulebook evaluation made before it: one set while the third leg is being
// reviewed refuses that leg and every later one, and only the first two are
// on the wire.
func TestSimulatedTWSFreezeStopsABasketAtTheLegItReaches(t *testing.T) {
	d := basketDesk(t, 4)
	reviewed := 0
	var onReview func()
	onReview = func() {
		if reviewed++; reviewed == 3 {
			d.planFreeze(true)
			return
		}
		d.sim.BeforeNextWhatIfAnswer(onReview)
	}
	d.sim.BeforeNextWhatIfAnswer(onReview)
	res := d.submitBasket()
	if len(res.Legs) != 5 || !res.Legs[0].Placed || !res.Legs[1].Placed {
		t.Fatalf("the legs before the freeze: %+v", res.Legs)
	}
	for i, leg := range res.Legs[2:] {
		if leg.Placed || len(leg.Blockers) == 0 || !strings.Contains(strings.ToLower(leg.Blockers[0].Message), "trading controls changed") && !strings.Contains(leg.Blockers[0].Message, "frozen") {
			t.Errorf("leg %d under the freeze: placed %v, blockers %+v", i+3, leg.Placed, leg.Blockers)
		}
		t.Logf("leg %d: %+v", i+3, leg.Blockers)
	}
	if sent := len(d.realPlaces()); sent != 2 {
		t.Fatalf("%d orders on the wire, want the 2 before the freeze", sent)
	}
}

// BS3. The same freeze set between two legs, after the second was placed.
func TestSimulatedTWSFreezeBetweenTwoLegsStopsTheNext(t *testing.T) {
	d := basketDesk(t, 2)
	cands := d.heldCandidates()
	rules := d.srv.basketRules(t.Context(), 0)
	for _, c := range cands[:2] {
		if leg := d.srv.reduceLegSubmit(t.Context(), c, 0, rpc.OrderOriginAgent, "", rules); !leg.Placed {
			t.Fatalf("%s before the freeze: %+v", c.Row.Symbol, leg.Blockers)
		}
	}
	d.planFreeze(true)
	leg := d.srv.reduceLegSubmit(t.Context(), cands[2], 0, rpc.OrderOriginAgent, "", rules)
	if leg.Placed || len(leg.Blockers) == 0 || len(d.realPlaces()) != 2 {
		t.Fatalf("the leg after the freeze: placed %v, blockers %+v, %d orders sent", leg.Placed, leg.Blockers, len(d.realPlaces()))
	}
	t.Logf("%+v", leg.Blockers)
}

// heldCandidates are whole-line sales of the held stocks and long options, as
// a basket prepares them.
func (d *simDesk) heldCandidates() []reduction.Candidate {
	d.t.Helper()
	pos, err := d.srv.reducePositions(d.t.Context())
	if err != nil {
		d.t.Fatal(err)
	}
	var out []reduction.Candidate
	for _, row := range append(slices.Clone(pos.Stocks), pos.Options...) {
		if row.Quantity > 0 {
			out = append(out, reduction.Candidate{Row: row, Qty: int(row.Quantity)})
		}
	}
	return out
}

// BS4. A leg on a line whose earlier sale filled is held while the portfolio
// stream still shows the old quantity. 200 shares, 100 of them under a sold
// call: 100 are sold, the stream shows 200 as if nothing had happened, and a
// second sale of 100 would take the cover. A positions request answers the
// true quantity, so the leg waits and nothing is sent.
func TestSimulatedTWSALegWaitsForTheStreamToShowTheFillBefore(t *testing.T) {
	book, _, _ := coverBook(t, 200, 0)
	d, _ := optionDesk(t, book, true)
	d.waitFor("a current book", 30*time.Second, func() bool {
		pos := d.fullBook()
		return pos != nil && bookCurrent(*pos.Authority) && len(pos.Options) > 0
	})
	cands := d.heldCandidates()
	i := slices.IndexFunc(cands, func(c reduction.Candidate) bool { return c.Row.ConID == planSYNA })
	half := cands[i]
	half.Qty = 100

	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold})
	first := d.srv.reduceLegSubmit(t.Context(), half, 0, rpc.OrderOriginAgent, "", nil)
	if !first.Placed {
		t.Fatalf("the first sale: %+v", first.Blockers)
	}
	d.waitFor("the order at the broker", 10*time.Second, func() bool { return len(d.realPlaces()) == 1 })
	if err := d.sim.Fill(d.realPlaces()[0].OrderID, 0, 0); err != nil {
		t.Fatal(err)
	}
	d.waitStatus(first.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" })
	d.sim.Book().SetPosition(planSYNA, 200, 48)
	d.sim.PushAccount()
	d.waitFor("the stream to show the old quantity", 10*time.Second, func() bool {
		pos, _ := d.srv.coverPositions(t.Context())
		return pos != nil && slices.ContainsFunc(pos.Stocks, func(row rpc.PositionView) bool { return row.ConID == planSYNA && row.Quantity == 200 })
	})
	d.srv.testSeams.reduceFillSnapshotForTest = func(context.Context, time.Duration) ([]*ibkr.RawPosition, error) {
		return []*ibkr.RawPosition{{Account: d.srv.currentBrokerStateScope().Account, Contract: ibkr.Contract{ConID: planSYNA}, Position: 100}}, nil
	}
	next := d.srv.reduceLegSubmit(t.Context(), half, 0, rpc.OrderOriginAgent, "", nil)
	if next.Placed || len(next.Blockers) == 0 || !strings.Contains(next.Blockers[0].Message, "has not caught up with broker fills") || len(d.realPlaces()) != 1 {
		t.Fatalf("the second sale on the old quantity: placed %v, blockers %+v, %d orders sent", next.Placed, next.Blockers, len(d.realPlaces()))
	}
}
