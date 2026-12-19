// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/pkg/ibkr/twssim"
)

// coverBook is the option book with SYNA held as shares shares, long long
// 55 calls at the fourth expiry and one 60 call sold at the third: the long
// call expires no earlier, so it covers the sold one when it is held.
func coverBook(t *testing.T, shares, long float64) (*twssim.Book, int, int) {
	t.Helper()
	book := simOptionsBook(t)
	exps := twssim.OptionExpiries(time.Now())
	longID, ok1 := book.OptionConIDFor(planSYNA, exps[3], 55, "C")
	shortID, ok2 := book.OptionConIDFor(planSYNA, exps[2], 60, "C")
	if !ok1 || !ok2 {
		t.Fatal("the SYNA calls are not listed")
	}
	book.SetPosition(planSYNA, shares, 48)
	book.SetPosition(longID, long, 210)
	book.SetPosition(shortID, -1, 80)
	return book, longID, shortID
}

func (d *simDesk) synaStop() (rpc.TradeProposal, bool) {
	d.t.Helper()
	snap, rerr := dispatchJSON[rpc.TradeProposalSnapshot](d.t, d.srv, rpc.MethodTradeProposalsRefresh, rpc.TradeProposalRefreshParams{})
	if rerr != nil {
		d.t.Fatalf("proposals: %+v", rerr)
	}
	for _, p := range snap.Proposals {
		if p.Bucket == rpc.TradeProposalBucketTrailingStop && p.Contract.ConID == planSYNA {
			return p, true
		}
	}
	return rpc.TradeProposal{}, false
}

// D2a. 300 SYNA shares under one sold call no long call covers: the stop
// Canary proposes is for the 200 shares that cover nothing, and says so.
func TestSimulatedTWSStockStopLeavesOutCoveringShares(t *testing.T) {
	book, _, _ := coverBook(t, 300, 0)
	d, _ := optionDesk(t, book, true)
	p, ok := d.synaStop()
	if !ok {
		t.Fatal("no stop row for SYNA")
	}
	if p.Quantity != 200 || !strings.Contains(strings.Join(p.Details, " "), "100 of the 300 shares cover short calls") {
		t.Fatalf("stop for %d, details %q; want 200 with the 100 covering shares named", p.Quantity, p.Details)
	}
}

// D2b. 100 shares under one sold call: every share covers it, so the row
// is blocked in plain words and nothing is sent.
func TestSimulatedTWSFullyCoveredStockGetsNoStop(t *testing.T) {
	book, _, _ := coverBook(t, 100, 0)
	d, _ := optionDesk(t, book, true)
	p, ok := d.synaStop()
	if !ok {
		t.Fatal("no row for SYNA: a covered line must show why it has no stop")
	}
	blocked := false
	for _, b := range p.Blockers {
		blocked = blocked || b.Code == stockStopCoverCode && strings.Contains(b.Message, "all 100 shares of SYNA cover short calls")
	}
	if !blocked || p.State != rpc.TradeProposalStateBlocked {
		t.Fatalf("row state %s, blockers %+v; want blocked by %s", p.State, p.Blockers, stockStopCoverCode)
	}
	if frames := d.allPlaces(); len(frames) != 0 {
		t.Fatalf("%d order frames were sent", len(frames))
	}
}

// D2b2. SYNA held on two stock lines of 100 shares, one sold call: either
// line could be the cover, so neither gets a stop. Before 2026-12-13 each
// line counted the other as the cover and both got a stop for all 100.
func TestSimulatedTWSTwoLinesOfOneSymbolBothKeepTheCover(t *testing.T) {
	book, _, _ := coverBook(t, 100, 0)
	const secondLine = 900901
	book.AddInstrument(twssim.Instrument{ConID: secondLine, Symbol: "SYNA", SecType: "STK", Exchange: "SMART", PrimaryExch: "TSE", Currency: "USD", TradingClass: "SYNA", LongName: "SYNTHETIC A INC", MinTick: 0.01, Price: 50, Spread: 0.02})
	book.SetPosition(secondLine, 100, 48)
	d, _ := optionDesk(t, book, true)
	snap, rerr := dispatchJSON[rpc.TradeProposalSnapshot](t, d.srv, rpc.MethodTradeProposalsRefresh, rpc.TradeProposalRefreshParams{})
	if rerr != nil {
		t.Fatalf("proposals: %+v", rerr)
	}
	rows := 0
	for _, p := range snap.Proposals {
		if p.Bucket != rpc.TradeProposalBucketTrailingStop || p.Contract.ConID != planSYNA && p.Contract.ConID != secondLine {
			continue
		}
		rows++
		blocked := false
		for _, b := range p.Blockers {
			blocked = blocked || b.Code == stockStopCoverCode
		}
		if !blocked || p.State != rpc.TradeProposalStateBlocked {
			t.Errorf("line %d: stop for %d shares, state %s, blockers %+v; want blocked by %s", p.Contract.ConID, p.Quantity, p.State, p.Blockers, stockStopCoverCode)
		}
	}
	if rows != 2 {
		t.Fatalf("%d stop rows for the two SYNA lines, want 2", rows)
	}
	if frames := d.allPlaces(); len(frames) != 0 {
		t.Fatalf("%d order frames were sent", len(frames))
	}
}

// D2c. The long call covers the sold call, so the 100 shares may go; with
// a stop on those shares already working at the broker, a hand sale of the
// long call would leave the sold call with nothing, and is refused.
func TestSimulatedTWSHandSaleCountsAWorkingStopOnTheSameName(t *testing.T) {
	book, longID, _ := coverBook(t, 100, 1)
	d, exps := optionDesk(t, book, true)
	long := rpc.ContractParams{ConID: longID, Symbol: "SYNA", SecType: "OPT", Exchange: "SMART", Currency: "USD", Expiry: exps[3], Strike: 55, Right: "C", Multiplier: 100, TradingClass: "SYNA"}
	limit := 1.0
	sale := rpc.OrderPreviewParams{Action: "SELL", Contract: long, Quantity: 1, OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"}
	if _, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, sale); rerr != nil {
		t.Fatalf("with nothing working the long call may be sold, the shares cover: %+v", rerr)
	}
	if _, err := d.sim.AddOutsideTrail(planSYNA, 100, 2, 46); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.srv.brokerOpenOrderInventory(t.Context(), true); err != nil {
		t.Fatalf("open orders: %v", err)
	}
	_, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, sale)
	if rerr == nil || !strings.Contains(rerr.Message, "1 short call on SYNA uncovered, counting the orders already working on SYNA") {
		t.Fatalf("hand sale of the long call beside a working stop on the shares: %+v, want the uncovered-short refusal", rerr)
	}
}

// D2d. The same 300 shares: the stop row is for 200, but protection armed
// on the full position would trail all 300 and sell the 100 under the sold
// call with them. The queue refuses it when it is prepared.
func TestSimulatedTWSFullPositionTrailNeverTakesTheCover(t *testing.T) {
	book, _, _ := coverBook(t, 300, 0)
	d, _ := optionDesk(t, book, true)
	p, ok := d.synaStop()
	if !ok {
		t.Fatal("no stop row for SYNA")
	}
	e := d.srv.tradeProposals
	scope := e.currentScope()
	q, err := e.QueuePrepare(t.Context(), rpc.TradeProposalQueuePrepareParams{OwnerOrder: true, FullPosition: true, Key: p.Key, Revision: p.Revision, AccountID: scope.Account, AccountMode: scope.Mode})
	if err != nil || q.Accepted || len(q.Blockers) == 0 || q.Blockers[0].Code != previewUncoveredShortCode {
		t.Fatalf("full-position trail on 300 shares under a sold call: accepted %v, blockers %+v, err %v; want %s", q.Accepted, q.Blockers, err, previewUncoveredShortCode)
	}
	if frames := d.allPlaces(); len(frames) != 0 {
		t.Fatalf("the refused protection sent %d order frames", len(frames))
	}
}
