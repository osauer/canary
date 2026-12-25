// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// mandateTestNow is a Wednesday during the US session.
var mandateTestNow = time.Date(2026, 10, 14, 15, 0, 0, 0, time.UTC)

// mandateReductionCall is a held call in the book's own currency.
func mandateReductionCall(symbol string, conID int, contracts, strike, spot, mark float64, expiry string) rpc.PositionView {
	iv := 0.4
	mv := contracts * 100 * mark
	return rpc.PositionView{Symbol: symbol, SecType: rpc.SecTypeOption, ConID: conID, Exchange: "SMART", Currency: "EUR",
		Quantity: contracts, Multiplier: 100, Mark: mark, AvgCost: mark * 100, MarketValue: mv, MarketValueBase: &mv,
		Expiry: expiry, Strike: strike, Right: "C", IV: &iv, Underlying: new(spot),
		TradingClass: symbol, DataType: rpc.MarketDataLive}
}

func mandateReductionBook(rows ...rpc.PositionView) *rpc.PositionsResult {
	pos := &rpc.PositionsResult{AsOf: mandateTestNow, Portfolio: &rpc.PositionsPortfolio{BaseCurrency: "EUR"}}
	for _, row := range rows {
		if row.SecType == rpc.SecTypeOption {
			pos.Options = append(pos.Options, row)
		} else {
			pos.Stocks = append(pos.Stocks, row)
		}
	}
	return pos
}

// mandateReductionFuture is a held Micro S&P future as the portfolio stream
// spells it.
func mandateReductionFuture(conID int, contracts, mark float64) rpc.PositionView {
	return rpc.PositionView{Symbol: "MES", SecType: rpc.SecTypeFuture, ConID: conID, PrimaryExch: "CME", Currency: "USD", LocalSymbol: "MESZ6", TradingClass: "MES", Expiry: "20261218",
		Quantity: contracts, Multiplier: 5, Mark: mark, FXRate: new(0.9), DataType: rpc.MarketDataLive}
}

func openMarketTestCoreStore(t *testing.T) *corestore.Store {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod market authority dir: %v", err)
	}
	store, err := corestore.Open(context.Background(), corestore.Options{
		Path: filepath.Join(dir, "daemon.db"),
	})
	if err != nil {
		t.Fatalf("open market authority: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}
