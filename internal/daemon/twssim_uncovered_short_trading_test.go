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

// U1. A hand-placed sale of the bought put of the SYNB bear put spread,
// driven through the real preview path against the simulated broker: it is
// refused before any frame is sent, not even a WhatIf, and names the sold
// put it would leave uncovered. The spread is still held as it was.
func TestSimulatedTWSHandPlacedSaleNeverUncoversAShortOption(t *testing.T) {
	d, _ := optionDesk(t, nil, true)
	st := d.heldVertical()
	var long rpc.ContractParams
	for _, leg := range st.Legs {
		if leg.Ratio > 0 {
			long = leg.Contract
		}
	}
	if long.ConID <= 0 {
		t.Fatalf("no bought leg in %+v", st)
	}
	limit := 1.0
	_, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "SELL",
		Contract: long, Quantity: 1, OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
	if rerr == nil || !strings.Contains(rerr.Message, "short put on SYNB uncovered") {
		t.Fatalf("hand-placed sale of the spread's bought put: %+v, want the uncovered-short refusal", rerr)
	}
	if frames := d.allPlaces(); len(frames) != 0 {
		t.Fatalf("the refused sale sent %d order frames", len(frames))
	}
	if units := d.strategyUnits(st.ID); units != st.Units {
		t.Fatalf("the spread holds %d units after the refusal, want %d", units, st.Units)
	}
}

// synbLongPut picks the bought 120 put of the SYNB bear put spread.
func synbLongPut(b *twssim.Book, exps []string) int {
	id, _ := b.OptionConIDFor(900002, exps[3], 120, "P")
	return id
}

// U2. The same sale placed before the open: the owner's queue refuses it
// when it is prepared, so nothing is signed and nothing waits for the open.
func TestSimulatedTWSQueuedHandSaleNeverUncoversAShortOption(t *testing.T) {
	d, long, _ := saleDeskWithSpread(t, 15, 40*time.Second, synbLongPut)
	long.Symbol, long.TradingClass = "SYNB", "SYNB"
	e := d.srv.engines.tradeProposals
	scope := e.currentScope()
	floor := 1.0
	q, err := e.QueuePrepare(t.Context(), rpc.TradeProposalQueuePrepareParams{OwnerOrder: true, AccountID: scope.Account, AccountMode: scope.Mode,
		Order: &rpc.OrderPreviewParams{Contract: long, Action: "SELL", Quantity: 1, OrderType: "LMT", TIF: "DAY", LimitPrice: &floor}})
	if err != nil || q.Accepted || len(q.Blockers) == 0 || q.Blockers[0].Code != previewUncoveredShortCode {
		t.Fatalf("queued sale of the spread's bought put: accepted %v, blockers %+v, err %v; want %s", q.Accepted, q.Blockers, err, previewUncoveredShortCode)
	}
	if frames := d.allPlaces(); len(frames) != 0 {
		t.Fatalf("the refused queue sent %d order frames", len(frames))
	}
}

// U3. A sale queued while it uncovered nothing is judged again when it is
// sent: the sold puts appear before the open, and the queued sale of the
// bought puts is held, never sent.
func TestSimulatedTWSQueuedHandSaleIsJudgedAgainAtTheOpen(t *testing.T) {
	var short int
	d, long, _ := saleDeskBook(t, 15, 40*time.Second, synbLongPut, func(b *twssim.Book) {
		short, _ = b.OptionConIDFor(900002, twssim.OptionExpiries(time.Now())[3], 110, "P")
		b.SetPosition(short, 0, 0)
	})
	long.Symbol, long.TradingClass = "SYNB", "SYNB"
	q := d.queueSale(long, 1, 1.0)
	d.sim.Book().SetPosition(short, -15, 100)
	d.sim.PushAccount()
	rec := d.saleSettled(q.Queue.Terms.QueueID, 90*time.Second)
	if frames := d.allPlaces(); len(frames) != 0 || rec.State == rpc.QueuedAuthSent {
		t.Fatalf("the queued sale was sent (%d frames, state %s, hold %q) with 15 short puts against it", len(frames), rec.State, rec.HoldCode)
	}
	t.Logf("held: state %s, hold %q", rec.State, rec.HoldCode)
}
