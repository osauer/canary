// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// quoteBudget is longer than any round of quotes may last.
const quoteBudget = 5 * time.Second

// callSide is the call picker with Canary's default bands.
var callSide = defaultSide("C")

func defaultSide(right string) Side {
	p := policyfiles.DefaultAddHorizons()
	if right == "P" {
		return Side{Right: "P", Horizons: p.Puts, Now: time.Now}
	}
	return Side{Right: "C", Horizons: p.Calls, Now: time.Now}
}

// waitAll returns a func that blocks until n callers arrived, or fails.
func waitAll(t *testing.T, n int) func() {
	var mu sync.Mutex
	arrived, all := 0, make(chan struct{})
	return func() {
		mu.Lock()
		if arrived++; arrived == n {
			close(all)
		}
		mu.Unlock()
		select {
		case <-all:
		case <-time.After(2 * time.Second):
			t.Errorf("only %d of %d ran at once", arrived, n)
		}
	}
}

func contractOf(c ibkrlib.Contract) rpc.ContractParams {
	return rpc.ContractParams{ConID: c.ConID, Symbol: c.Symbol, SecType: c.SecType, Exchange: c.Exchange, PrimaryExch: c.PrimaryExch, Currency: c.Currency, Expiry: c.Expiry, Strike: c.Strike, Right: c.Right, Multiplier: c.Multiplier, TradingClass: c.TradingClass, LocalSymbol: c.LocalSymbol}
}
