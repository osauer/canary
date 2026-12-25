// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rulefacts

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestPortfolioTargetUniverseNeverTurnsAnUnresolvedOrConflictingWatchIntoZero(t *testing.T) {
	p := &risk.PortfolioPlanPolicy{Targets: []risk.PortfolioPlanTarget{{Symbol: "SYNA", ConID: 101, Currency: "USD"}}}
	a := &rpc.AccountResult{BaseCurrency: "USD"}
	positions := &rpc.PositionsResult{Stocks: []rpc.PositionView{{ConID: 101, Symbol: "SYNA", SecType: "STK", Currency: "USD", Quantity: 10, Mark: 100}}}
	w := &rpc.Watchlist{Symbols: []rpc.WatchlistContract{{ConID: 101, Symbol: "SYNA", SecType: "STK", Currency: "USD"}, {Symbol: "SYNB", SecType: "STK", Currency: "USD"}}}
	e, u := PortfolioTargets(p, a, positions, w, time.Now())
	if len(e) != 2 || e[0].Quantity != 10 || e[1].Complete || len(u) != 1 {
		t.Fatalf("%+v %+v", e, u)
	}
	w.Symbols[0].ConID = 999
	e, _ = PortfolioTargets(p, a, positions, w, time.Now())
	if len(e) != 3 {
		t.Fatal("conflicting listing was silently combined")
	}
}
