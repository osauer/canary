// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reduction

import (
	"math"
	"slices"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// netDollarDelta measures the whole signed book in base currency.
// Any unmeasured holding makes the net direction unusable for a sweep.
func netDollarDelta(pos *rpc.PositionsResult) (net float64, complete bool) {
	if pos == nil || !stateio.AccountDataCurrent(pos.Authority) {
		return 0, false
	}
	baseCcy := ""
	if pos.Portfolio != nil {
		baseCcy = pos.Portfolio.BaseCurrency
	}
	complete = true
	add := func(row rpc.PositionView, isOption bool) {
		if !isOption && holdings.Defunct(row) {
			return // no market and no value: no exposure to measure
		}
		if row.Stale {
			complete = false
			return
		}
		dd, ok := bookdelta.DollarDelta(row, isOption)
		if !ok {
			complete = false
			return
		}
		rate, ok := bookdelta.BaseRate(row, baseCcy)
		if !ok {
			complete = false
			return
		}
		next := net + dd*rate
		if math.IsNaN(next) || math.IsInf(next, 0) {
			complete = false
			return
		}
		net = next
	}
	for _, o := range pos.Options {
		add(o, true)
	}
	for _, st := range pos.Stocks {
		add(st, false)
	}
	return net, complete
}

// Kept reasons for TradeProposalReduceKept.
const (
	KeptLocked     = "locked"
	keptShort      = "short"
	keptOutOfScope = "out_of_scope"
)

// UnlockedBook is the book a sweep may act on: every locked line is
// taken out and disclosed as kept. A lock names an underlying, so the keep
// list is resolved against this book first: the shares and every option on
// them go together. What a net sweep counts is
// ExposureBook's.
func UnlockedBook(pos *rpc.PositionsResult, locks rpc.HoldingLocks) (*rpc.PositionsResult, []rpc.TradeProposalReduceKept) {
	if pos == nil || len(locks.Locks) == 0 {
		return pos, nil
	}
	var kept []rpc.TradeProposalReduceKept
	resolved := locks.Resolve(pos)
	keep := func(rows []rpc.PositionView) []rpc.PositionView {
		out := make([]rpc.PositionView, 0, len(rows))
		for _, row := range rows {
			if resolved.Locked(row.ConID) {
				kept = append(kept, rpc.TradeProposalReduceKept{ConID: row.ConID, Symbol: normSym(row.Symbol), Reason: KeptLocked, Role: resolved.Role(row.ConID)})
				continue
			}
			out = append(out, row)
		}
		return out
	}
	book := *pos
	book.Stocks = keep(pos.Stocks)
	book.Options = keep(pos.Options)
	return &book, kept
}

// ExposureBook is the book whose net delta sets a net sweep's
// direction and size: every line but a locked hedge. A hedge the owner
// locked never sets the direction: a hedge is a hedge because the owner says
// so. A locked core line is exposure the
// owner keeps, so it counts though it is never traded, and the unlocked
// protection over it is not read as a bare short (a sweep that left the core
// out would sell the core's puts).
func ExposureBook(pos *rpc.PositionsResult, locks rpc.HoldingLocks) *rpc.PositionsResult {
	if pos == nil || len(locks.Locks) == 0 {
		return pos
	}
	resolved := locks.Resolve(pos)
	counted := func(rows []rpc.PositionView) []rpc.PositionView {
		return slices.DeleteFunc(slices.Clone(rows), func(row rpc.PositionView) bool {
			return resolved.Locked(row.ConID) && resolved.Role(row.ConID) == rpc.HoldingLockRoleHedge
		})
	}
	book := *pos
	book.Stocks, book.Options = counted(pos.Stocks), counted(pos.Options)
	return &book
}
