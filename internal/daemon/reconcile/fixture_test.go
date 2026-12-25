// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reconcile

import (
	"time"

	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// valuationSample is one day both books cover: a statement's closing row and
// single-day report, and the runtime sample taken on it.
func valuationSample() (flexstmt.EquityRow, flexstmt.Statement, rpc.ReconRuntimeValuation) {
	day := time.Date(2026, 9, 23, 0, 0, 0, 0, time.UTC)
	row := flexstmt.EquityRow{ReportDate: day, TotalBase: 100000}
	st := flexstmt.Statement{AccountID: "U1234567", FromDate: day, ToDate: day, WhenGenerated: day.Add(30 * time.Hour), Equity: []flexstmt.EquityRow{row},
		FX:        &flexstmt.FXSnapshot{Day: "2026-09-23", SingleDay: true, BaseCurrency: "EUR", NAV: 100000, Book: map[string]float64{"EUR": 50000, "USD": 50000}, Rates: map[string]float64{"EUR": 1, "USD": 1}},
		Positions: []flexstmt.OpenPosition{{ConID: 101, AccountID: "U1234567", Currency: "USD", AssetClass: "STK", ReportDate: day, LevelOfDetail: "SUMMARY", Quantity: new(100.0), Multiplier: new(1.0), MarkPrice: new(100.0)}},
	}
	sample := rpc.ReconRuntimeValuation{AsOf: day.Add(22 * time.Hour), BaseCurrency: "EUR", EquityBase: 98000,
		Currencies: map[string]rpc.ReconNativeValuation{"EUR": {Equity: 50000, FXRate: 1}, "USD": {Equity: 50000, FXRate: .96}},
		Positions:  []rpc.ReconPositionValuation{{ConID: 101, Currency: "USD", AssetClass: "STK", Quantity: 100, Multiplier: 1, MarketValue: 10000, Mark: 100, ObservedAt: day.Add(22 * time.Hour)}},
	}
	return row, st, sample
}
