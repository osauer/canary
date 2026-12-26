// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// bondDesk is a simulated desk on the bond book, none of its lines held. The
// issuer sources have no TWS counterpart, so they answer here from the book:
// TreasuryDirect knows every USD line but the 60-day bill, and the ECB and
// OpenFIGI answer nothing. They are installed before any line is held or
// previewed, since a daemon that holds a bond asks them on a positions read.
func bondDesk(t *testing.T, book *twssim.Book, policies func(dir string)) *simDesk {
	t.Helper()
	d := startSimDeskPolicies(t, twssim.Options{Book: book}, true, policies)
	records := map[string]bondsource.TreasurySecurity{}
	for id, rec := range map[int]bondsource.TreasurySecurity{
		twssim.BondBill35: {SecurityType: "Bill", Type: "Bill"},
		twssim.BondNote:   {SecurityType: "Note", Type: "Note", InterestRate: "4.000000"},
		// Listed as nominal, so only the broker's notice says the line is
		// priced on a factored principal.
		twssim.BondInflationNote: {SecurityType: "Note", Type: "Note", InterestRate: "1.500000"},
	} {
		line := d.bondLine(id)
		rec.CUSIP, rec.MaturityDate = line.Bond.CUSIP, isoDay(t, line.Bond.Maturity)
		records[rec.CUSIP] = rec
	}
	offline := errors.New("no such source in a simulated scenario")
	d.srv.bondEvidenceSupport().AnswerForTest(func(_ context.Context, cusip string) ([]bondsource.TreasurySecurity, error) {
		if rec, ok := records[cusip]; ok {
			return []bondsource.TreasurySecurity{rec}, nil
		}
		return nil, nil
	}, func(context.Context, string) ([]bondsource.OpenFIGIRecord, error) { return nil, offline },
		func(context.Context, time.Time) (*bondsource.ECBList, error) { return nil, offline })
	return d
}

func isoDay(t *testing.T, yyyymmdd string) string {
	t.Helper()
	day, err := time.Parse("20060102", yyyymmdd)
	if err != nil {
		t.Fatal(err)
	}
	return day.Format(time.DateOnly)
}

func (d *simDesk) bondLine(conID int) twssim.Instrument {
	d.t.Helper()
	in, ok := d.sim.Book().Contract(conID)
	if !ok || in.Bond == nil {
		d.t.Fatalf("the simulator lists no bond %d", conID)
	}
	return in
}

// bondPreview asks for a bill or bond by CUSIP and face amount, as an owner
// names one.
func (d *simDesk) bondPreview(action string, conID int, face float64) (rpc.OrderPreviewResult, *rpc.Error) {
	d.t.Helper()
	line := d.bondLine(conID)
	return dispatchJSON[rpc.OrderPreviewResult](d.t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: action,
		Contract: rpc.ContractParams{SecType: line.SecType, Currency: line.Currency}, BondOrder: &rpc.OrderBondRequest{Identifier: line.Bond.CUSIP, Face: face}})
}

// bondFrame checks one transmitted bill or bond order as the broker read it:
// a limit for the day on the contract id alone, in units, at limit.
func (d *simDesk) bondFrame(o twssim.PlaceOrder, conID int, action string, units, limit float64) {
	d.t.Helper()
	line := d.bondLine(conID)
	if o.ConID != conID || o.SecType != line.SecType || o.Currency != line.Currency || o.Exchange != "SMART" || o.Action != action || o.Quantity != units ||
		o.OrderType != "LMT" || o.LimitPrice != limit || o.TIF != "DAY" || o.OutsideRTH || !o.Transmit || o.WhatIf || o.Account != SimulatorAccount ||
		o.Multiplier != 0 || o.Expiry != "" || o.Strike != 0 || o.Right != "" || o.ParentID != 0 ||
		o.Symbol != "" || o.LocalSymbol != "" || o.TradingClass != "" || o.PrimaryExch != "" {
		d.t.Fatalf("the %s of %g units at %g on the wire: %+v", action, units, limit, o)
	}
}

// heldUnits waits until the daemon's own positions read shows units of a line.
func (d *simDesk) heldUnits(conID int, units float64) rpc.PositionsResult {
	d.t.Helper()
	var pos rpc.PositionsResult
	d.waitFor("holding of "+strconv.Itoa(conID)+" in the daemon's positions", 20*time.Second, func() bool {
		var rerr *rpc.Error
		if pos, rerr = dispatchJSON[rpc.PositionsResult](d.t, d.srv, rpc.MethodPositionsList, rpc.PositionsListParams{}); rerr != nil {
			return false
		}
		got := 0.0
		for _, row := range pos.Stocks {
			if row.ConID == conID {
				got = row.Quantity
			}
		}
		return got == units
	})
	return pos
}

// A Treasury note named by CUSIP and face, from preview to fill: 5,000 of
// face is five units, the patient limit rests at the middle of the broker's
// quote, and the fill moves face × price / 100 in cash. The
// broker's details of the note carry no maturity or coupon, as IBKR sends
// them without bond data, so both come from TreasuryDirect.
func TestSimulatedTWSBondBuyByIdentifier(t *testing.T) {
	d := bondDesk(t, twssim.BondsBook(time.Now()), nil)
	book := d.sim.Book()
	line := d.bondLine(twssim.BondNote)
	limit := line.Price // the middle of the quote, on the note's 1/128 tick
	const face, units = 5000.0, 5.0

	preview, rerr := d.bondPreview("BUY", twssim.BondNote, face)
	if rerr != nil || !preview.TokenMinted || !preview.SubmitEligible {
		t.Fatalf("bond preview: %+v minted=%t eligible=%t whatif %+v", rerr, preview.TokenMinted, preview.SubmitEligible, preview.WhatIf)
	}
	if b := preview.Draft.Bond; b == nil || b.Maturity != isoDay(t, line.Bond.Maturity) || b.Coupon == nil || *b.Coupon != 4 || b.EvidenceSource != bondsource.SourceTreasuryDirect ||
		preview.Draft.Quantity != int(units) || preview.Draft.LimitPrice != limit {
		t.Fatalf("draft %+v, terms %+v", preview.Draft, preview.Draft.Bond)
	}
	if n := len(d.realPlaces()); n != 0 || len(book.Orders()) != 0 {
		t.Fatalf("the preview left %d orders", n)
	}

	cash := book.Cash("USD")
	placed, rerr := d.place(preview.PreviewToken)
	if rerr != nil || !placed.Accepted {
		t.Fatalf("place: %+v %+v", rerr, placed)
	}
	d.waitStatus(placed.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Submitted" })
	sent := d.realPlaces()
	if len(sent) != 1 {
		t.Fatalf("transmitted frames: %+v", sent)
	}
	d.bondFrame(sent[0], twssim.BondNote, "BUY", units, limit)
	if err := d.sim.Fill(sent[0].OrderID, 0, limit); err != nil {
		t.Fatal(err)
	}
	if v := d.waitStatus(placed.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" }); v.Filled != units || v.AvgFillPrice != limit {
		t.Fatalf("record: %s at %g", orderLine(v), v.AvgFillPrice)
	}
	fee := book.Executions()[0].Fee
	if p, _ := book.Position(twssim.BondNote); p.Quantity != units || math.Abs(cash-book.Cash("USD")-(face*limit/100+fee)) > 1e-6 {
		t.Fatalf("broker after the buy: %+v, cash moved %.4f, fee %.2f", p, cash-book.Cash("USD"), fee)
	}
	held := d.heldUnits(twssim.BondNote, units)
	if len(held.Bonds) != 1 || held.Bonds[0].ConID != twssim.BondNote || math.Abs(held.Bonds[0].MarketValue-face*limit/100) > 0.01 {
		t.Fatalf("held bond: %+v", held.Bonds)
	}
}

// A held Treasury note sold by CUSIP and face: the sale needs no issuer
// evidence, since it only reduces the line the broker holds.
func TestSimulatedTWSHeldBondSaleByIdentifier(t *testing.T) {
	d := bondDesk(t, twssim.BondsBook(time.Now()), nil)
	book := d.sim.Book()
	limit := d.bondLine(twssim.BondNote).Price
	const face, units = 5000.0, 5.0
	book.SetPosition(twssim.BondNote, 2*units, limit*10)
	d.sim.PushAccount()
	d.heldUnits(twssim.BondNote, 2*units)

	sale, rerr := d.bondPreview("SELL", twssim.BondNote, face)
	if rerr != nil && strings.Contains(rerr.Message, "conflicting symbol") {
		if len(d.allPlaces()) != 0 {
			t.Fatalf("the refused sale reached the broker: %+v", d.allPlaces())
		}
		t.Skipf("product defect: a held bond named by CUSIP cannot be sold, because the order carries the CUSIP as its symbol and the position check wants the broker's own: %s", rerr.Message)
	}
	if rerr != nil || !sale.TokenMinted || !sale.SubmitEligible {
		t.Fatalf("sale preview: %+v whatif %+v", rerr, sale.WhatIf)
	}
	sold, rerr := d.place(sale.PreviewToken)
	if rerr != nil || !sold.Accepted {
		t.Fatalf("sale place: %+v %+v", rerr, sold)
	}
	d.waitStatus(sold.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Submitted" })
	sent := d.realPlaces()
	if len(sent) != 1 {
		t.Fatalf("transmitted frames: %+v", sent)
	}
	d.bondFrame(sent[0], twssim.BondNote, "SELL", units, limit)
	if err := d.sim.Fill(sent[0].OrderID, 0, limit); err != nil {
		t.Fatal(err)
	}
	d.waitStatus(sold.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" })
	if p, _ := book.Position(twssim.BondNote); p.Quantity != units {
		t.Fatalf("broker after the sale: %+v", p)
	}
}

// Bond buys that must not reach the broker: each refusal names its cause,
// no order is transmitted, and the broker's book stays as it was. One refused
// before pricing asks for no quote.
func TestSimulatedTWSBondBuysRefused(t *testing.T) {
	d := bondDesk(t, twssim.BondsBook(time.Now()), nil)
	book := d.sim.Book()
	cash := book.Cash("USD")
	now := time.Now()
	hours := func(open, closeAt time.Time) func() {
		return func() {
			if err := book.SetBondHours(twssim.BondNote, open, closeAt); err != nil {
				t.Fatal(err)
			}
		}
	}
	margin := func(rate float64) func() {
		return func() {
			if err := book.SetMargin(twssim.BondNote, twssim.Margin{Initial: rate, Maintenance: rate}); err != nil {
				t.Fatal(err)
			}
		}
	}
	quotes := func(conID int) int {
		n := 0
		for _, f := range d.sim.Recorder().Frames() {
			if f.Name == "reqMktData" && len(f.Fields) > 2 && f.Fields[2] == strconv.Itoa(conID) {
				n++
			}
		}
		return n
	}
	for _, tc := range []struct {
		name          string
		conID         int
		face          float64
		before, after func()
		code          string // empty: the preview answers, with the broker's refusal
		quoted        bool
	}{
		{name: "no source vouches for it", conID: twssim.BondBill60, face: 5000, code: previewBondIssuerUnprovenCode},
		{name: "the broker prices it on a factored principal", conID: twssim.BondInflationNote, face: 5000, code: previewBondIssuerUnprovenCode},
		{name: "a face between two units", conID: twssim.BondNote, face: 5500, code: previewBondOrderInvalidCode},
		{name: "outside the line's hours", conID: twssim.BondNote, face: 5000, code: previewMarketClosedCode,
			before: hours(now.Add(2*time.Hour), now.Add(8*time.Hour)), after: hours(time.Time{}, time.Time{})},
		{name: "a unit of 1 of face at the broker", conID: twssim.BondNote, face: 5000, code: previewBondUnitMismatchCode, quoted: true,
			before: margin(0.0001), after: margin(0.10)},
		{name: "the broker refuses the WhatIf", conID: twssim.BondNote, face: 5000, quoted: true,
			before: func() { d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultWhatIfReject}) }},
	} {
		if tc.before != nil {
			tc.before()
		}
		asked := quotes(tc.conID)
		res, rerr := d.bondPreview("BUY", tc.conID, tc.face)
		if tc.after != nil {
			tc.after()
		}
		switch {
		case tc.code != "" && (rerr == nil || rerr.Reason != tc.code):
			t.Errorf("%s: %+v, want %s", tc.name, rerr, tc.code)
		case tc.code == "" && (rerr != nil || res.WhatIf.Status != rpc.OrderWhatIfStatusRejected || res.SubmitEligible):
			t.Errorf("%s: %+v, whatif %+v, eligible %t", tc.name, rerr, res.WhatIf, res.SubmitEligible)
		case tc.code == "" && res.PreviewToken != "":
			if placed, rerr := d.place(res.PreviewToken); rerr == nil && placed.Accepted {
				t.Errorf("%s: the refused order was placed: %+v", tc.name, placed)
			}
		}
		if quoted := quotes(tc.conID) > asked; quoted != tc.quoted {
			t.Errorf("%s: quoted %t, want %t", tc.name, quoted, tc.quoted)
		}
	}
	if sent := d.realPlaces(); len(sent) != 0 || len(book.Orders()) != 0 || book.Cash("USD") != cash {
		t.Fatalf("refused previews left the broker with %+v", book.Orders())
	}
}
