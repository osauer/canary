// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
	ibkr "github.com/osauer/canary/v4/pkg/ibkr"
)

// The hedge's admission needs positions, the mandate's book and the broker's
// receipt to agree on every line. Each difference is refused by its own
// name, positions before the book and the book before the receipt.
func TestIndexHedgeAuthorityRefusesDisagreeingBooks(t *testing.T) {
	stock := mandateReductionStock("SPY", 9101, 3000, 50)
	held := func(conID int, secType, account string, quantity float64) *ibkr.RawPosition {
		return &ibkr.RawPosition{Account: account, Contract: ibkr.Contract{ConID: conID, Symbol: "SPY", SecType: secType, Currency: "EUR"}, Position: quantity}
	}
	other := stock
	other.ConID = 0
	unknown := stock
	unknown.Quantity = math.NaN()
	future := rpc.PositionView{Symbol: "MES", SecType: "FUT", ConID: 7001, Currency: "EUR", Quantity: -1, Multiplier: 5}
	cash := rpc.PositionView{Symbol: "USD", SecType: "CASH", Quantity: 100}
	bond := rpc.PositionView{Symbol: "SYNB", SecType: "BOND", Quantity: 5}
	for name, tc := range map[string]struct {
		positions []rpc.PositionView
		receipt   []*ibkr.RawPosition
		want      string
	}{
		"agree":                       {[]rpc.PositionView{stock}, []*ibkr.RawPosition{held(9101, "STK", "DU1234567", 3000)}, ""},
		"cash and bonds are left out": {[]rpc.PositionView{cash, bond, stock}, []*ibkr.RawPosition{nil, held(0, "CASH", "DU1234567", 9), held(0, "BOND", "DU1234567", 9), held(9101, "STK", "DU1234567", 3000)}, ""},
		"another account's line":      {[]rpc.PositionView{stock}, []*ibkr.RawPosition{held(1, "STK", "DU7654321", 9), held(9101, "STK", "DU1234567", 3000)}, ""},
		"no contract id":              {[]rpc.PositionView{other}, nil, "portfolio quantity identity is unknown"},
		"no quantity":                 {[]rpc.PositionView{unknown}, nil, "portfolio quantity identity is unknown"},
		"a line twice":                {[]rpc.PositionView{stock, stock}, nil, "portfolio contract is duplicated"},
		"a future in another currency": {[]rpc.PositionView{stock, future}, nil,
			"held Micro S&P identity or quantity is unknown"},
		"the book holds more":          {[]rpc.PositionView{}, []*ibkr.RawPosition{held(0, "STK", "DU1234567", 1)}, "modeled holdings differ"},
		"receipt without an account":   {[]rpc.PositionView{stock}, []*ibkr.RawPosition{held(9101, "STK", "", 3000)}, "unknown account scope"},
		"receipt without a contract":   {[]rpc.PositionView{stock}, []*ibkr.RawPosition{held(0, "STK", "DU1234567", 3000)}, "receipt has unknown identity or quantity"},
		"receipt twice":                {[]rpc.PositionView{stock}, []*ibkr.RawPosition{held(9101, "STK", "DU1234567", 3000), held(9101, "STK", "DU1234567", 3000)}, "duplicate contracts"},
		"receipt of another class":     {[]rpc.PositionView{stock}, []*ibkr.RawPosition{held(9101, "OPT", "DU1234567", 1)}, "conflicting identity"},
		"receipt of another quantity":  {[]rpc.PositionView{stock}, []*ibkr.RawPosition{held(9101, "STK", "DU1234567", 1500)}, "has not caught up with broker fills"},
		"receipt of a line not held":   {[]rpc.PositionView{stock}, []*ibkr.RawPosition{held(9101, "STK", "DU1234567", 3000), held(9102, "STK", "DU1234567", 1)}, "has not caught up with broker fills"},
		"receipt misses the held line": {[]rpc.PositionView{stock}, nil, "has not caught up with broker fills"},
	} {
		t.Run(name, func(t *testing.T) {
			s := hedgeOrderServer(t, 25, stock)
			s.testSeams.reducePositionsForTest = func(context.Context) (*rpc.PositionsResult, error) {
				return &rpc.PositionsResult{Stocks: tc.positions}, nil
			}
			s.testSeams.reduceFillSnapshotForTest = func(context.Context, time.Duration) ([]*ibkr.RawPosition, error) { return tc.receipt, nil }
			got, err := s.prepareIndexHedgeAuthority(t.Context(), brokerWriteTransactionBinding{testOnly: true, riskBaseCurrency: "EUR"}, hedgeSale(5), 1)
			if tc.want == "" {
				if err != nil || got == nil || got.heldShort != 0 || len(got.pending) != 0 {
					t.Fatalf("got %+v, %v", got, err)
				}
				return
			}
			if got != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %+v, %v; want %q", got, err, tc.want)
			}
		})
	}
}
