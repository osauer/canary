// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quoterow

import (
	"testing"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// An order's session gate reads the listing's own calendar. Every listing Canary
// has a calendar for used to fall through to New York's, except Germany and
// London.
func TestStockOrderSessionFollowsTheListing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		contract rpc.ContractParams
		want     marketcal.Market
	}{
		{"Hong Kong by primary", rpc.ContractParams{Exchange: "SMART", PrimaryExch: "SEHK", Currency: "HKD"}, marketcal.MarketHKHKEX},
		{"Hong Kong by exchange", rpc.ContractParams{Exchange: "SEHK", Currency: "HKD"}, marketcal.MarketHKHKEX},
		{"Singapore by exchange", rpc.ContractParams{Exchange: "SGX", Currency: "SGD"}, marketcal.MarketSGSGX},
		{"Tokyo through SMART", rpc.ContractParams{Exchange: "SMART", PrimaryExch: "TSEJ", Currency: "JPY"}, marketcal.MarketJPTSE},
		{"Sydney", rpc.ContractParams{Exchange: "SMART", PrimaryExch: "ASX", Currency: "AUD"}, marketcal.MarketAUASX},
		{"a symbol with only its currency", rpc.ContractParams{Exchange: "SMART", Currency: "HKD"}, marketcal.MarketHKHKEX},
		{"a dollar line in Singapore", rpc.ContractParams{Exchange: "SGX", Currency: "USD"}, marketcal.MarketSGSGX},
		{"Xetra", rpc.ContractParams{Exchange: "SMART", PrimaryExch: "IBIS2", Currency: "EUR"}, marketcal.MarketDEXetra},
		{"London", rpc.ContractParams{Exchange: "SMART", PrimaryExch: "LSEETF", Currency: "GBP"}, marketcal.MarketUKLSE},
		{"a US stock", rpc.ContractParams{Exchange: "SMART", PrimaryExch: "NASDAQ", Currency: "USD"}, marketcal.MarketUSEquity},
		{"nothing named", rpc.ContractParams{}, marketcal.MarketUSEquity},
		{"Toronto has no calendar", rpc.ContractParams{Exchange: "SMART", PrimaryExch: "TSE", Currency: "CAD"}, marketcal.MarketUSEquity},
	} {
		if got := StockMarket(tc.contract); got != tc.want {
			t.Errorf("%s: market = %s, want %s", tc.name, got, tc.want)
		}
	}
}
