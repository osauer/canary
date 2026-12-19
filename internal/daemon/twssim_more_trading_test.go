// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"math"
	"strings"
	"testing"

	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/pkg/ibkr/twssim"
)

// A working option order holds a stock add (stock_add.go:477-494): the plan
// is held with the reason the owner reads.
func TestSimulatedTWSWorkingOptionOrderHoldsAStockAdd(t *testing.T) {
	d, _ := optionDesk(t, nil, true)
	call := d.call60()
	preview, rerr := d.optionPreview(*call.Contract, 1, *call.Quote.Bid, "")
	if rerr != nil {
		t.Fatalf("option preview: %+v", rerr)
	}
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold})
	placed, rerr := d.place(preview.PreviewToken)
	if rerr != nil {
		t.Fatalf("option place: %+v", rerr)
	}
	d.waitStatus(placed.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Submitted" })
	plan := d.plan(synaAdd)
	if len(plan.Blockers) == 0 {
		t.Fatalf("a stock add beside a working option order: %+v", plan)
	}
	t.Logf("the owner reads: %s (%s)", plan.Blockers[0].Message, plan.Blockers[0].Kind)
}

// A EUR line on Xetra previews; a GBP line on the LSE, quoted in pence (price
// magnifier 100), is refused at the plan and at the preview, in words, and
// nothing reaches the wire for it: not the order, not a what-if. The
// simulated line stands at 250 pence and the add asks for 2.51, the same
// price in pounds; before the refusal that limit went to the broker as it
// was.
func TestSimulatedTWSEuropeanAdds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		add     rpc.AddParams
		refused bool
	}{
		{"EUR-IBIS", rpc.AddParams{Contract: rpc.ContractParams{Symbol: "SYNE", Currency: "EUR"}, LimitPrice: 40.10, Quantity: 10}, false},
		{"GBP-LSE", rpc.AddParams{Contract: rpc.ContractParams{Symbol: "SYNG", Currency: "GBP"}, LimitPrice: 2.51, Quantity: 10}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := startSimDesk(t, twssim.Options{Book: twssim.EuropeanBook()}, true)
			plan := d.plan(tc.add)
			t.Logf("plan: quantity %d, blockers %+v, warnings %d", plan.Quantity, plan.Blockers, len(plan.Warnings))
			pv, rerr := d.preview(tc.add)
			msg := ""
			if rerr != nil {
				msg = rerr.Code + ": " + rerr.Message
			}
			t.Logf("preview: %q minted %t", msg, pv.TokenMinted)
			for _, f := range d.allPlaces() {
				t.Logf("frame %s %s %v at %v exchange %s/%s algo %q", f.Order.Action, f.Order.Symbol, f.Order.Quantity, f.Order.LimitPrice, f.Order.Exchange, f.Order.PrimaryExch, f.Order.AlgoStrategy)
			}
			if len(d.realPlaces()) != 0 {
				t.Fatal("a preview transmitted an order")
			}
			if !tc.refused {
				if rerr != nil || !pv.TokenMinted || len(plan.Blockers) != 0 {
					t.Fatalf("a line priced in its own currency was refused: plan %+v, preview %q", plan.Blockers, msg)
				}
				return
			}
			const words = "1/100 of its currency"
			if len(plan.Blockers) == 0 || !strings.Contains(plan.Blockers[0].Message, words) {
				t.Fatalf("the plan for a line quoted in pence: blockers %+v, want one naming the unit", plan.Blockers)
			}
			if rerr == nil || pv.TokenMinted || !strings.Contains(rerr.Message, words) {
				t.Fatalf("the preview for a line quoted in pence: %q minted %t, want a refusal naming the unit", msg, pv.TokenMinted)
			}
			if n := len(d.allPlaces()); n != 0 {
				t.Fatalf("%d frames went to the broker for a line quoted in pence, want none", n)
			}
		})
	}
}

// A hand order on the line quoted in pence is refused the same way.
func TestSimulatedTWSHandOrderOnAPenceLineIsRefused(t *testing.T) {
	d := startSimDesk(t, twssim.Options{Book: twssim.EuropeanBook()}, true)
	limit := 2.51
	pv, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "BUY",
		Contract: rpc.ContractParams{Symbol: "SYNG", SecType: "STK", Currency: "GBP", Exchange: "SMART"}, Quantity: 10, OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
	if rerr == nil || pv.TokenMinted || !strings.Contains(rerr.Message, "1/100 of its currency") {
		t.Fatalf("hand order on a line quoted in pence: %+v minted %t, want a refusal naming the unit", rerr, pv.TokenMinted)
	}
	// A trailing stop, the order a stop proposal becomes when it is previewed
	// or submitted, is refused the same way: its stop and trail are prices in
	// the same unknown unit.
	pct := 5.0
	pv, rerr = dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "SELL",
		Contract: rpc.ContractParams{Symbol: "SYNG", SecType: "STK", Currency: "GBP", Exchange: "SMART"}, Quantity: 10, OrderType: rpc.OrderTypeTRAIL, TIF: "GTC",
		Trail: &rpc.OrderTrailSpec{OffsetType: "percent", TrailingPercent: &pct, InitialStopPrice: 2.40}})
	if rerr == nil || pv.TokenMinted || !strings.Contains(rerr.Message, "1/100 of its currency") {
		t.Fatalf("trailing stop on a line quoted in pence: %+v minted %t, want a refusal naming the unit", rerr, pv.TokenMinted)
	}
	if n := len(d.allPlaces()); n != 0 {
		t.Fatalf("%d frames went to the broker, want none", n)
	}
}

// The example book (owner's asset mix, with a defunct zero-value line on
// DOLLR4LOT and option rows reporting AMEX): the vertical is grouped at 15
// units and a unit is previewed.
func TestSimulatedTWSOwnerMixBook(t *testing.T) {
	book, err := twssim.LoadBook("../../pkg/ibkr/twssim/testdata/owner-mix-book.json")
	if err != nil {
		t.Fatal(err)
	}
	setSessions(t, true)
	d := startSimDesk(t, twssim.Options{Book: book}, true)
	st := d.heldVertical()
	if st.Units != 15 || !st.Actionable {
		t.Fatalf("vertical %+v", st)
	}
	for _, l := range st.Legs {
		t.Logf("leg %s %s %v exchange %q", l.Contract.Right, l.Contract.Expiry, l.Contract.Strike, l.Contract.Exchange)
	}
	// The defunct line is answered "No security definition" on every probe.
	// The connector marks a symbol inactive only after two such answers in
	// ten minutes (pkg/ibkr/connector.go:1327-1328), and a fresh session
	// probes it once, so here it is not yet classified terminal
	// (handlers.go:813) and the add is held on it; the live book's row is
	// classified. The answer is recorded for the report.
	plan := d.plan(synaAdd)
	t.Logf("stock add on the owner mix: quantity %d, blockers %+v", plan.Quantity, plan.Blockers)
	pv, rerr := d.strategyPreview(st, "add", 1, new(8.0))
	if rerr != nil || !pv.TokenMinted {
		t.Fatalf("strategy add on the owner mix: %+v", rerr)
	}
}

// A held stock that lost its quote without the broker calling it dead holds
// every stock add with the sentence the owner reads.
func TestSimulatedTWSUnquotedHoldingHoldsAStockAdd(t *testing.T) {
	book := twssim.Default()
	book.AddInstrument(twssim.Instrument{ConID: 940002, Symbol: "SYNY", SecType: "STK", Exchange: "SMART", PrimaryExch: "NYSE", Currency: "USD", MinTick: 0.01})
	book.SetPosition(940002, 50, 10)
	d := startSimDesk(t, twssim.Options{Book: book}, true)
	plan := d.plan(synaAdd)
	const want = "held SYNY has no current price or currency conversion, so the book's stock exposure cannot be measured; refresh, or reconcile that holding"
	if len(plan.Blockers) == 0 || plan.Blockers[0].Message != want {
		t.Fatalf("plan beside an unquoted holding: %+v", plan.Blockers)
	}
}

// A EUR-base book file of USD options and USD cash: the vertical's added
// unit and a USD stock add are priced through the EUR.USD pair the loader
// lists, and both previews mint.
func TestSimulatedTWSEURBaseBook(t *testing.T) {
	book, err := twssim.LoadBook("../../pkg/ibkr/twssim/testdata/eur-base-book.json")
	if err != nil {
		t.Fatal(err)
	}
	setSessions(t, true)
	d := startSimDesk(t, twssim.Options{Book: book}, true)
	st := d.heldVertical()
	if st.Units != 15 || !st.Actionable {
		t.Fatalf("vertical %+v", st)
	}
	if pv, rerr := d.strategyPreview(st, "add", 1, new(4.2)); rerr != nil || !pv.TokenMinted {
		t.Fatalf("strategy add on a EUR book: %+v", rerr)
	}
	add := rpc.AddParams{Contract: rpc.ContractParams{Symbol: "SYNB", Currency: "USD"}, LimitPrice: 120.10, Quantity: 5}
	pv, rerr := d.preview(add)
	if rerr != nil || !pv.TokenMinted {
		t.Fatalf("stock add on a EUR book: %+v", rerr)
	}
	if pv.BaseCurrency != "EUR" || math.Abs(pv.FXRate-0.92) > 0.001 {
		t.Fatalf("stock add priced at %v %s per USD, want the book's 0.92 EUR", pv.FXRate, pv.BaseCurrency)
	}
}
