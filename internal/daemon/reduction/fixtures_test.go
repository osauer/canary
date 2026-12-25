// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reduction

import (
	"math"

	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	reduceTestStockConID  = 101
	reduceTestOptionConID = 202
)

func stockRow(qty float64) rpc.PositionView {
	return rpc.PositionView{Symbol: "SYN", SecType: "STK", ConID: reduceTestStockConID, Currency: "USD", Exchange: "SMART", Quantity: qty, Mark: 25}
}

func optionRow(qty float64) rpc.PositionView {
	return rpc.PositionView{Symbol: "SYN", SecType: "OPTION", ConID: reduceTestOptionConID, Currency: "USD", Exchange: "SMART",
		Quantity: qty, Mark: 2.5, Right: "C", Strike: 30, Expiry: "20261218", Multiplier: 100, Delta: new(0.5), Underlying: new(25.0)}
}

func testBook(stocks, options []rpc.PositionView) *rpc.PositionsResult {
	return &rpc.PositionsResult{
		Stocks:    stocks,
		Options:   options,
		Portfolio: &rpc.PositionsPortfolio{BaseCurrency: "USD"},
		Authority: &rpc.AccountDataAuthority{
			Scope:        rpc.AccountDataScope{AccountID: "DU1234567", AccountMode: rpc.AccountModePaper},
			Availability: rpc.AccountDataAvailable, Freshness: rpc.AccountDataFreshnessCurrent,
		},
	}
}

func findCandidate(cands []Candidate, conID int) (Candidate, bool) {
	for _, c := range cands {
		if c.Row.ConID == conID {
			return c, true
		}
	}
	return Candidate{}, false
}

func approxEqual(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func keptReason(kept []rpc.TradeProposalReduceKept, conID int) string {
	for _, k := range kept {
		if k.ConID == conID {
			return k.Reason
		}
	}
	return ""
}

// A book of longs and long index puts large enough to make it net short. The
// net sweep followed the net direction and sold the puts; the owner expected
// the longs cut and the puts kept.
func longsAndPuts() *rpc.PositionsResult {
	return testBook([]rpc.PositionView{
		{Symbol: "LONG", SecType: "STOCK", ConID: 1, Currency: "USD", Quantity: 100, Mark: 100},
		{Symbol: "TECH", SecType: "STOCK", ConID: 2, Currency: "USD", Quantity: 7, Mark: 400},
		{Symbol: "SHRT", SecType: "STOCK", ConID: 3, Currency: "USD", Quantity: -50, Mark: 80},
	}, []rpc.PositionView{
		{Symbol: "SPY", SecType: "OPTION", ConID: 9, Currency: "USD", Quantity: 4, Right: "P", Multiplier: 100, Delta: new(-0.5), Underlying: new(600.0)},
	})
}

func blockerCode(blockers []rpc.TradingBlocker) string {
	if len(blockers) == 0 {
		return ""
	}
	return blockers[0].Code
}
