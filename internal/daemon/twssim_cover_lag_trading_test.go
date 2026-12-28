// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/reduction"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// lagDesk holds shares SYNA and long 55 calls beside one sold 60 call.
func lagDesk(t *testing.T, shares, long float64) (*simDesk, int, int) {
	t.Helper()
	book, longID, shortID := coverBook(t, shares, long)
	d, _ := optionDesk(t, book, true)
	d.waitFor("a current book", 30*time.Second, func() bool {
		pos := d.fullBook()
		return pos != nil && bookCurrent(*pos.Authority) && len(pos.Options) > 0
	})
	return d, longID, shortID
}

// handOrder previews an order as a person enters it and returns its token.
func (d *simDesk) handOrder(action string, conID, qty int, limit float64) (string, *rpc.Error) {
	d.t.Helper()
	in, _ := d.sim.Book().Contract(conID)
	c := rpc.ContractParams{ConID: conID, Symbol: in.Symbol, SecType: in.SecType, Exchange: "SMART", Currency: in.Currency}
	if in.SecType == "OPT" {
		c.Expiry, c.Strike, c.Right, c.Multiplier, c.TradingClass = in.Expiry, in.Strike, in.Right, 100, in.TradingClass
	}
	res, rerr := dispatchJSON[rpc.OrderPreviewResult](d.t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: action, Contract: c, Quantity: qty, OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
	return res.PreviewToken, rerr
}

func (d *simDesk) heldCandidate(conID, qty int) reduction.Candidate {
	d.t.Helper()
	cands := d.heldCandidates()
	i := slices.IndexFunc(cands, func(c reduction.Candidate) bool { return c.Row.ConID == conID })
	if i < 0 {
		d.t.Fatalf("contract %d is not held", conID)
	}
	cands[i].Qty = qty
	return cands[i]
}

// sellUnshown sells and fills one order while the portfolio stream lags it.
func (d *simDesk) sellUnshown(c reduction.Candidate) {
	d.t.Helper()
	d.sim.HoldPortfolioRows(true)
	leg := d.srv.reduceLegSubmit(d.t.Context(), c, 0, rpc.OrderOriginAgent, "", nil)
	if !leg.Placed {
		d.t.Fatalf("the first sale: %+v", leg.Blockers)
	}
	d.waitStatus(leg.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" })
}

const lagWords = "filled and the holdings do not show it yet"

// CL1. One sold call is covered by shares or by a long call. One cover is sold
// and filled, and the portfolio stream still shows it. The order that would
// sell the other cover, or the rest of the same line, is refused and nothing
// is sent, whether a reduction or a person asks. Once the stream shows the
// fill the order is judged on it: here it is refused for what it would do.
func TestSimulatedTWSNoSaleTakesTheCoverWhileTheHoldingsLagAFill(t *testing.T) {
	for _, tc := range []struct {
		name         string
		shares, long float64
		firstCall    bool // the first sale is the long call, not 100 shares
		nextCall     bool
	}{
		{"the same line", 200, 0, false, false},
		{"the shares, then the long call", 100, 1, false, true},
		{"the long call, then the shares", 100, 1, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, longID, _ := lagDesk(t, tc.shares, tc.long)
			pick := func(call bool) reduction.Candidate {
				if call {
					return d.heldCandidate(longID, 1)
				}
				return d.heldCandidate(planSYNA, 100)
			}
			first, next := pick(tc.firstCall), pick(tc.nextCall)
			limit := 49.0
			if tc.nextCall {
				limit = 0.5
			}
			// Reviewed while both covers were held: the send judges it again.
			early, rerr := d.handOrder("SELL", next.Row.ConID, next.Qty, limit)
			if rerr != nil {
				t.Fatalf("the review before anything was sold: %+v", rerr)
			}
			d.sellUnshown(first)

			if _, rerr := d.place(early); rerr == nil || !strings.Contains(rerr.Message, lagWords) {
				t.Errorf("the send of an order reviewed before: %+v, want it to wait for the holdings", rerr)
			}
			if _, rerr := d.handOrder("SELL", next.Row.ConID, next.Qty, limit); rerr == nil || !strings.Contains(rerr.Message, lagWords) {
				t.Errorf("a hand order: %+v, want it to wait for the holdings", rerr)
			}
			leg := d.srv.reduceLegSubmit(t.Context(), next, 0, rpc.OrderOriginAgent, "", nil)
			if leg.Placed || len(leg.Blockers) == 0 || !strings.Contains(leg.Blockers[0].Message, lagWords) {
				t.Errorf("a reduction: placed %v, blockers %+v, want it to wait for the holdings", leg.Placed, leg.Blockers)
			}
			if sent := len(d.realPlaces()); sent != 1 {
				t.Fatalf("%d orders on the wire, want the first sale alone", sent)
			}

			d.sim.HoldPortfolioRows(false)
			d.waitFor("the order to be judged on the fill", 10*time.Second, func() bool {
				_, rerr := d.handOrder("SELL", next.Row.ConID, next.Qty, limit)
				return rerr != nil && strings.Contains(rerr.Message, "would leave 1 short call on SYNA uncovered")
			})
			if sent := len(d.realPlaces()); sent != 1 {
				t.Fatalf("%d orders on the wire after the holdings caught up, want 1", sent)
			}
		})
	}
}

// CL4. A person sells one call in TWS against 100 shares with no short call
// before it, and it fills while the portfolio stream lags. The daemon hears its
// execution alone. The shares are then the call's cover, though no short call
// shows yet: their sale waits, by hand and as a reduction, and is refused for
// what it would do once the call shows.
func TestSimulatedTWSNoSaleTakesTheCoverOfACallJustSoldInTWS(t *testing.T) {
	book, _, _ := coverBook(t, 100, 0)
	callID, ok := book.OptionConIDFor(planSYNA, twssim.OptionExpiries(time.Now())[2], 60, "C")
	if !ok {
		t.Fatal("the SYNA call is not listed")
	}
	book.SetPosition(callID, 0, 0)
	setSessions(t, true)
	d := startSimDesk(t, twssim.Options{Book: book, MasterClientID: 15}, true)
	d.waitFor("a current book", 30*time.Second, func() bool {
		pos := d.fullBook()
		return pos != nil && bookCurrent(*pos.Authority) && len(pos.Stocks) > 0
	})
	shares := d.heldCandidate(planSYNA, 100)
	early, rerr := d.handOrder("SELL", planSYNA, 100, 49)
	if rerr != nil {
		t.Fatalf("the review before the call was sold: %+v", rerr)
	}
	d.sim.HoldPortfolioRows(true)
	id, err := d.sim.AddOutsideOrder(callID, "SELL", 1, 0.5)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.sim.Fill(id, 0, 0); err != nil {
		t.Fatal(err)
	}
	d.waitFor("the call's execution", 10*time.Second, func() bool {
		views, _, err := d.srv.loadOrderViews()
		return err == nil && slices.ContainsFunc(views, func(v rpc.OrderView) bool { return v.ConID == callID && v.Filled == 1 && v.Action == "" })
	})

	if _, rerr := d.place(early); rerr == nil || !strings.Contains(rerr.Message, lagWords) {
		t.Errorf("the send of an order reviewed before: %+v, want it to wait for the holdings", rerr)
	}
	if _, rerr := d.handOrder("SELL", planSYNA, 100, 49); rerr == nil || !strings.Contains(rerr.Message, lagWords) {
		t.Errorf("a hand order: %+v, want it to wait for the holdings", rerr)
	}
	leg := d.srv.reduceLegSubmit(t.Context(), shares, 0, rpc.OrderOriginAgent, "", nil)
	if leg.Placed || len(leg.Blockers) == 0 || !strings.Contains(leg.Blockers[0].Message, lagWords) {
		t.Errorf("a reduction: placed %v, blockers %+v, want it to wait for the holdings", leg.Placed, leg.Blockers)
	}
	d.sim.HoldPortfolioRows(false)
	d.waitFor("the sale to be judged on the sold call", 10*time.Second, func() bool {
		_, rerr := d.handOrder("SELL", planSYNA, 100, 49)
		return rerr != nil && strings.Contains(rerr.Message, "would leave 1 short call on SYNA uncovered")
	})
	if sent := len(d.realPlaces()); sent != 0 {
		t.Fatalf("%d orders on the wire, want none", sent)
	}
}

// CL5. An order report that arrives while the fills are read holds up nothing
// that is safe. The sale of a stock without options, and a stop's exemption,
// pass however often it happens; the sale of shares under a sold call is
// refused only when the second read is overtaken as well.
func TestSimulatedTWSAReportDuringTheFillReadHoldsNothingSafe(t *testing.T) {
	const spy = 756733 // no options on it
	d, _, _ := lagDesk(t, 300, 0)
	d.sim.Book().SetPosition(spy, 20, 590)
	d.sim.PushAccount()
	d.waitFor("the SPY line", 10*time.Second, func() bool {
		pos := d.fullBook()
		return pos != nil && slices.ContainsFunc(pos.Stocks, func(row rpc.PositionView) bool { return row.ConID == spy })
	})
	if _, err := d.sim.AddOutsideOrder(spy, "SELL", 1, 900); err != nil {
		t.Fatal(err)
	}
	pos, _ := d.srv.coverPositions(t.Context())
	generation := d.srv.gatewayConnectorForTest().OrderLifecycleGeneration
	for _, tc := range []struct {
		symbol    string
		overtaken int
		refused   bool
	}{{"SPY", 1, false}, {"SPY", 2, false}, {"SYNA", 1, false}, {"SYNA", 2, true}} {
		// A report arrives right after a read took its frontier: the first and
		// the third look at it, the second asking whether it moved.
		looks := 0
		d.srv.testSeams.reduceFillGenerationForTest = func() uint64 {
			at := generation()
			if looks++; looks%2 == 1 && looks < 2*tc.overtaken {
				d.sim.Churn(1)
				d.waitFor("the report", 10*time.Second, func() bool { return generation() > at })
			}
			return at
		}
		err := d.srv.ensureCoverFillsShown(t.Context(), pos, pos, tc.symbol, "C", nil)
		if (err != nil) != tc.refused {
			t.Errorf("%s, overtaken %d times: %v, want refused %v", tc.symbol, tc.overtaken, err, tc.refused)
		}
	}
	d.srv.testSeams.reduceFillGenerationForTest = nil
}

// CL2. The wait ends by itself. 300 shares under one sold call: 100 are sold
// and filled unseen, the next 100 wait, and pass as they are once the holdings
// show the fill. Meanwhile an order that takes no cover away is never held: a
// purchase, the sold call bought back, and the sale of a stock no option was
// sold on, its own fill unseen too.
func TestSimulatedTWSTheWaitForAFillEndsAndHoldsNothingElse(t *testing.T) {
	const spy = 756733 // no options on it
	d, _, shortID := lagDesk(t, 300, 0)
	d.sim.Book().SetPosition(spy, 20, 590)
	d.sim.PushAccount()
	d.waitFor("the SPY line", 10*time.Second, func() bool {
		pos := d.fullBook()
		return pos != nil && slices.ContainsFunc(pos.Stocks, func(row rpc.PositionView) bool { return row.ConID == spy })
	})
	other := d.heldCandidate(spy, 5)
	d.sellUnshown(d.heldCandidate(planSYNA, 100))
	d.sellUnshown(other)

	if _, rerr := d.handOrder("SELL", planSYNA, 100, 49); rerr == nil || !strings.Contains(rerr.Message, lagWords) {
		t.Fatalf("a sale of shares while the holdings lag: %+v", rerr)
	}
	for _, free := range []struct {
		name, action string
		conID        int
		limit        float64
	}{
		{"a purchase", "BUY", planSYNA, 49},
		{"the sold call bought back", "BUY", shortID, 0.5},
		{"a stock no option was sold on", "SELL", spy, 595},
	} {
		if _, rerr := d.handOrder(free.action, free.conID, 1, free.limit); rerr != nil {
			t.Errorf("%s while the holdings lag: %+v, want it reviewed", free.name, rerr)
		}
	}

	d.sim.HoldPortfolioRows(false)
	var token string
	d.waitFor("the waiting sale to pass", 10*time.Second, func() bool {
		var rerr *rpc.Error
		token, rerr = d.handOrder("SELL", planSYNA, 100, 49)
		return rerr == nil
	})
	if _, rerr := d.place(token); rerr != nil {
		t.Fatalf("the same sale after the holdings caught up: %+v", rerr)
	}
}

// CL3. A protective stop keeps the order cap while the holdings lag a fill: it
// is not exempt on shares that may be gone, and it says to try again. It is
// exempt again as soon as they agree.
func TestSimulatedTWSAStopIsNotExemptWhileTheHoldingsLagAFill(t *testing.T) {
	d, _, _ := lagDesk(t, 300, 0)
	inventory := func() protectiveExitInventory {
		return d.srv.captureProtectiveExitInventory(t.Context(), d.srv.currentTradingStatus(),
			rpc.OrderDraft{Action: "SELL", OrderType: "TRAIL", Quantity: 100, Contract: rpc.ContractParams{ConID: planSYNA, Symbol: "SYNA", SecType: "STK", Currency: "USD"}},
			rpc.OrderPositionImpact{Before: 300, After: 200, Effect: rpc.OrderPositionEffectReduce}, orderPreviewReplaceTarget{})
	}
	if inv := inventory(); !inv.Current || inv.CoverRefusal != "" {
		t.Fatalf("a stop on spare shares: %+v", inv)
	}
	d.sellUnshown(d.heldCandidate(planSYNA, 100))
	if inv := inventory(); !strings.Contains(inv.CoverRefusal, lagWords) || !strings.Contains(inv.CoverRefusal, "try again") {
		t.Fatalf("a stop while the holdings lag: refusal %q", inv.CoverRefusal)
	}
	d.sim.HoldPortfolioRows(false)
	d.waitFor("the stop to be exempt again", 10*time.Second, func() bool { return inventory().CoverRefusal == "" })
}
