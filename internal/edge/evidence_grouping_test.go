// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package edge

import (
	"reflect"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/flexstmt"
)

// TestLevelOptionBookEvidencePrecedence pins what the option book records:
// the statement's mark before a trade's closing price before a recorder
// quote, long calls only as held, and an expiry's trade as no order.
func TestLevelOptionBookEvidencePrecedence(t *testing.T) {
	trade := func(id string, conid int64, date, side string, qty, price, closing float64) flexstmt.Trade {
		return flexstmt.Trade{RecordID: id, TradeID: id, ConID: conid, AssetClass: "OPT", Side: side, LevelOfDetail: "EXECUTION",
			UnderlyingSymbol: "TESTA", ExecutedAt: dayTime(date, 15), Quantity: &qty, Price: &price, ClosePrice: &closing, OpenClose: "O"}
	}
	summary := trade("order-row", 1, "2026-03-10", "BUY", 7, 4, 4.2)
	summary.LevelOfDetail = "ORDER"
	st := flexstmt.Statement{
		AccountID: "U-SYNTHETIC", WhenGenerated: dayTime("2026-03-20", 1), ToDate: day("2026-03-19"),
		Coverage: []flexstmt.SectionCoverage{{Key: "open_positions", Present: true}},
		Instruments: []flexstmt.Instrument{
			{ConID: 1, UnderlyingSymbol: "testa", PutCall: "C", Strike: new(100.0), Expiry: "2026-06-19", Multiplier: new(10.0)},
			{ConID: 2, UnderlyingSymbol: "TESTA", PutCall: "P", Strike: new(90.0), Expiry: "2026-06-19"},
			{ConID: 3, UnderlyingSymbol: "TESTA", PutCall: "C", Strike: new(120.0), Expiry: "2026-03-12"},
		},
		Positions: []flexstmt.OpenPosition{
			{RecordID: "p1", ConID: 1, AssetClass: "OPT", ReportDate: day("2026-03-09"), Quantity: new(2.0), MarkPrice: new(9.0)},
			{RecordID: "p2", ConID: 2, AssetClass: "OPT", ReportDate: day("2026-03-09"), Quantity: new(-3.0), MarkPrice: new(1.0)},
			{RecordID: "p3", ConID: 9, AssetClass: "STK", ReportDate: day("2026-03-09"), Quantity: new(5.0), MarkPrice: new(100.0)},
		},
		Trades: []*flexstmt.Trade{
			new(trade("t0", 1, "2026-03-09", "BUY", 1, 8, 8.5)),
			new(trade("t1", 1, "2026-03-10", "SELL", 1, 4, 4.2)),
			new(trade("t2", 3, "2026-03-12", "SELL", 1, 0, 0.5)),
			new(trade("t3", 2, "2026-03-10", "BUY", 1, 1, 1.5)),
			new(summary),
		},
		OptionEvents: []flexstmt.OptionEvent{{RecordID: "e1", ConID: 3, TradeID: "t2", TransactionType: "Expiration"}},
	}
	quote := func(conid int64, date string, bid, ask float64) RecordedOptionMark {
		return RecordedOptionMark{ConID: conid, Underlying: "testa", Expiry: "2026-06-19", Strike: 100, Right: "c", Day: day(date), Bid: bid, Ask: ask}
	}
	b, err := NewLevelOptionBook([]flexstmt.Statement{st}, []RecordedOptionMark{
		quote(1, "2026-03-10", 7, 8), quote(0, "2026-03-11", 3, 4), quote(1, "2026-03-11", 5, 6),
		quote(1, "2026-03-12", 0, 4), quote(1, "2026-03-13", 4, 3), {ConID: 77, Underlying: "OTHER", Expiry: "2026-06-19", Strike: 1, Right: "C", Day: day("2026-03-11"), Bid: 1, Ask: 2},
	})
	if err != nil {
		t.Fatalf("NewLevelOptionBook: %v", err)
	}
	if want := map[int64]map[string]float64{
		1: {"2026-03-09": 9, "2026-03-10": 4.2, "2026-03-11": 3.5},
		2: {"2026-03-09": 1},
	}; !reflect.DeepEqual(b.marks, want) {
		t.Errorf("marks = %v, want %v", b.marks, want)
	}
	call := levelOptContract{conid: 1, symbol: "TESTA", strike: 100, expiry: "2026-06-19", weight: 20}
	if want := map[string]map[string][]levelOptContract{"2026-03-09": {"TESTA": {call}}}; !reflect.DeepEqual(b.held, want) {
		t.Errorf("held = %v, want %v", b.held, want)
	}
	if want := map[string]map[int64]float64{"2026-03-09": {1: 200, 2: -300}}; !reflect.DeepEqual(b.stated, want) {
		t.Errorf("stated = %v, want %v", b.stated, want)
	}
	fill := func(id string, conid int64, date string, qty, price, weight float64, lifecycle bool) levelOptFill {
		return levelOptFill{conid: conid, at: dayTime(date, 15), qty: qty, price: price, weight: weight, order: id, opening: true, lifecycle: lifecycle}
	}
	if want := map[string]map[string][]levelOptFill{"TESTA": {
		"2026-03-09": {fill("t0", 1, "2026-03-09", 1, 8, 10, false)},
		"2026-03-10": {fill("t1", 1, "2026-03-10", -1, 4, -10, false)},
		"2026-03-12": {fill("t2", 3, "2026-03-12", -1, 0, -100, true)},
	}}; !reflect.DeepEqual(b.fills, want) {
		t.Errorf("fills = %+v, want %+v", b.fills, want)
	}
}

// TestGroupTradesMoneyIsAbsentWhenOneFillLacksIt pins what an order's fills
// add up to, and which totals one incomplete fill withholds.
func TestGroupTradesMoneyIsAbsentWhenOneFillLacksIt(t *testing.T) {
	fill := func(id string, hour int, qty, price float64) flexstmt.Trade {
		return flexstmt.Trade{RecordID: id, AccountID: "U-SYNTHETIC", OrderID: "o1", TradeID: "trade-" + id, ConID: 1, Symbol: "SYN", AssetClass: "STK",
			Currency: "USD", Side: "SELL", LevelOfDetail: "EXECUTION", ExecutedAt: dayTime("2026-03-10", hour), Quantity: &qty, Price: &price,
			Multiplier: new(1.0), Commission: new(-1.0), Taxes: new(-0.5), FXRateToBase: new(0.5)}
	}
	group := func(t *testing.T, edit func(rows []flexstmt.Trade)) groupedTrade {
		t.Helper()
		rows := []flexstmt.Trade{fill("b", 16, -30, 12), fill("a", 15, -10, 8)}
		if edit != nil {
			edit(rows)
		}
		groups := groupTrades(rows, "EUR", nil)
		if len(groups) != 1 {
			t.Fatalf("groups = %d, want 1", len(groups))
		}
		return groups[0]
	}
	equal := func(name string, got *float64, want float64) {
		t.Helper()
		if got == nil || *got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	g := group(t, nil)
	equal("average price", g.vwap, 11)
	equal("notional", g.executionNotionalBase, 220)
	equal("costs", g.directCostsBase, 1.5)
	equal("rate", g.executionFX, 0.5)
	equal("multiplier", g.multiplier, 1)
	if g.delta != -40 || !g.queryComplete || g.costFXMissing || !g.executedAt.Equal(dayTime("2026-03-10", 16)) ||
		!reflect.DeepEqual(g.recordIDs, []string{"a", "b"}) || !reflect.DeepEqual(g.orderIDs, []string{"o1"}) {
		t.Errorf("group = %+v", g)
	}

	g = group(t, func(rows []flexstmt.Trade) { rows[1].Commission = nil })
	if g.directCostsBase != nil || g.costFXMissing || g.queryComplete || g.executionNotionalBase == nil {
		t.Errorf("a fill without commission: %+v", g)
	}
	g = group(t, func(rows []flexstmt.Trade) { rows[1].CommissionCurrency = "GBP" })
	if g.directCostsBase != nil || !g.costFXMissing || !g.queryComplete || g.executionNotionalBase == nil {
		t.Errorf("a commission without a rate: %+v", g)
	}
	g = group(t, func(rows []flexstmt.Trade) { rows[1].Price = nil })
	if g.executionNotionalBase != nil || g.directCostsBase == nil {
		t.Errorf("a fill without a price: %+v", g)
	}
	equal("average of the priced fills", g.vwap, 12)
	g = group(t, func(rows []flexstmt.Trade) { rows[0].Multiplier = new(100.0) })
	if g.multiplier != nil {
		t.Errorf("fills with different multipliers gave %v", *g.multiplier)
	}
	g = group(t, func(rows []flexstmt.Trade) { rows[0].ExecutedAt = time.Time{} })
	if !reflect.DeepEqual(g.recordIDs, []string{"a"}) {
		t.Errorf("an undated fill was grouped: %v", g.recordIDs)
	}
}

// Fills of one order that disagree on the multiplier have none, however many
// follow the disagreement.
func TestGroupedTradeKeepsNoDisputedMultiplier(t *testing.T) {
	fill := func(id string, multiplier float64) flexstmt.Trade {
		return flexstmt.Trade{RecordID: id, OrderID: "o1", ConID: 1, AssetClass: "OPT", Side: "BUY", LevelOfDetail: "EXECUTION",
			ExecutedAt: dayTime("2026-03-10", 15), Quantity: new(1.0), Price: new(2.0), Multiplier: &multiplier}
	}
	groups := groupTrades([]flexstmt.Trade{fill("a", 100), fill("b", 10), fill("c", 100)}, "USD", nil)
	if len(groups) != 1 {
		t.Fatalf("groups = %d, want 1", len(groups))
	}
	if m := groups[0].multiplier; m != nil {
		t.Errorf("multiplier = %v, want none", *m)
	}
}
