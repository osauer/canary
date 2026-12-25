// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondfacts

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// purchase is where a line's purchase came from: lots with their own
// dates (the journal), a price without a date (the broker's cost), or
// nothing, with the note saying why.
type purchase struct {
	lots        []risk.BondLot
	source      string
	note        string
	pricePer100 float64
	firstDate   time.Time
}

// view is the purchase as the console reads it.
func (p purchase) view(model yieldModel, maturity time.Time) *rpc.BondPurchase {
	if p.source == "" {
		return nil
	}
	out := &rpc.BondPurchase{PricePer100: p.pricePer100, Lots: len(p.lots), Source: p.source, Note: p.note}
	if !p.firstDate.IsZero() {
		out.Date = p.firstDate.Format(time.DateOnly)
	}
	return out
}

// purchaseLots reads the line's purchase. Every filled buy of the
// contract in the journal, in this account and mode, is a lot with its own
// fill price and first fill day; the lots are used when their face matches
// the held face. Otherwise the broker's average cost, read back from its
// market value, mark and unrealised gain (unit-free), gives the price, and
// the journal's earliest buy, when it has one, the date.
func purchaseLots(in Input, b *rpc.PositionBond, row rpc.PositionView, facePerUnit, heldFace float64) purchase {
	var lots []risk.BondLot
	var first time.Time
	journalFace, weighted := 0.0, 0.0
	for _, view := range in.Views {
		if view.ConID != b.ConID || !strings.EqualFold(strings.TrimSpace(view.Action), "BUY") || !(view.Filled > 0) || !(view.AvgFillPrice > 0) {
			continue
		}
		if !in.Scope.AccountMatches(view.Account) || !stateio.BrokerScopedModeMatches(view.Mode, in.Scope.Mode) {
			continue
		}
		if stateio.BrokerScopeAccountConcrete(view.Account) && stateio.BrokerScopeAccountConcrete(in.Scope.Account) && !strings.EqualFold(strings.TrimSpace(view.Account), strings.TrimSpace(in.Scope.Account)) {
			continue
		}
		at := firstFillTime(in.Events.Events(orderbook.OrderViewKey(view)), view)
		if at.IsZero() || at.After(in.Now) {
			continue
		}
		lotFace := view.Filled * facePerUnit
		lots = append(lots, risk.BondLot{Face: lotFace, PricePer100: view.AvgFillPrice, Date: marketcal.UTCDay(at)})
		journalFace += lotFace
		weighted += lotFace * view.AvgFillPrice
		if first.IsZero() || at.Before(first) {
			first = at
		}
	}
	if len(lots) > 0 && facePerUnit > 0 && math.Abs(journalFace-heldFace) <= math.Max(1, heldFace*0.005) {
		return purchase{lots: lots, source: rpc.BondPurchaseSourceJournal, pricePer100: weighted / journalFace, firstDate: marketcal.UTCDay(first)}
	}
	// The broker's cost, unit-free: cost = market value − unrealised gain,
	// so the price paid per 100 is mark × (1 − gain / market value).
	if !(b.Mark > 0) || row.MarketValue == 0 {
		return purchase{note: "the broker's average cost cannot be read without a mark and a market value"}
	}
	price := b.Mark * (1 - row.UnrealizedPnL/row.MarketValue)
	if !(price > 0) || math.IsNaN(price) || math.IsInf(price, 0) {
		return purchase{note: "the broker's average cost does not read as a price per 100"}
	}
	out := purchase{source: rpc.BondPurchaseSourceBrokerCost, pricePer100: price}
	switch {
	case len(lots) > 0:
		out.firstDate = marketcal.UTCDay(first)
		out.lots = []risk.BondLot{{Face: heldFace, PricePer100: price, Date: out.firstDate}}
		out.note = fmt.Sprintf("the journal's %d buy(s) cover %.0f of %.0f face; the broker's average cost prices the position from the first buy's day", len(lots), journalFace, heldFace)
	default:
		out.note = "the purchase date is unknown: the line was not bought through Canary, so the gain cannot be split"
	}
	return out
}

// firstFillTime is the earliest fill the journal holds for an order:
// the broker's execution time when it sent one, else the receipt.
func firstFillTime(events []rpc.OrderEvent, view rpc.OrderView) time.Time {
	var first time.Time
	for _, ev := range events {
		if !(ev.Filled > 0) || (ev.Type != orderbook.OrderJournalEventStatusUpdated && ev.Type != orderbook.OrderJournalEventBrokerAcknowledged) {
			continue
		}
		at := ev.At
		if exec, ok := orderbook.ParseExecTime(ev.ExecTime); ok {
			at = exec
		}
		if !at.IsZero() && (first.IsZero() || at.Before(first)) {
			first = at
		}
	}
	if first.IsZero() {
		first = view.UpdatedAt
	}
	return first.UTC()
}
