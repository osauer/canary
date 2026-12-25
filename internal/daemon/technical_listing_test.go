// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// The hk and sg shortcuts name the listing's own exchange and currency, because
// IBKR refuses those listings on SMART; de and uk stay SMART over a primary.
func TestTechnicalMarketShortcutsRouteToTheListing(t *testing.T) {
	for _, tc := range []struct {
		name                                     string
		in                                       rpc.TechnicalParams
		wantMarket, wantExch, wantPrimary, wantC string
	}{
		{"hong kong", rpc.TechnicalParams{Market: "hk"}, "hk", "SEHK", "", "HKD"},
		{"singapore in any case", rpc.TechnicalParams{Market: "SG"}, "sg", "SGX", "", "SGD"},
		{"an explicit exchange wins", rpc.TechnicalParams{Market: "hk", Exchange: "SEHKNTL", Currency: "CNH"}, "hk", "SEHKNTL", "", "CNH"},
		{"germany stays SMART over Xetra", rpc.TechnicalParams{Market: "de"}, "de", "SMART", "IBIS", "EUR"},
		{"london stays SMART over LSE", rpc.TechnicalParams{Market: "uk"}, "uk", "SMART", "LSE", "GBP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route, routed, err := technicalRoute(tc.in)
			if err != nil || !routed {
				t.Fatalf("route = %+v routed=%v err=%v", route, routed, err)
			}
			if route.Market != tc.wantMarket || route.Exchange != tc.wantExch || route.PrimaryExch != tc.wantPrimary || route.Currency != tc.wantC {
				t.Fatalf("route = %+v", route)
			}
			contract, _, _, err := normaliseStockQuoteContract(technicalContract(route, "700"))
			if err != nil || contract.Symbol != "700" || contract.Exchange != tc.wantExch || contract.PrimaryExch != tc.wantPrimary || contract.Currency != tc.wantC {
				t.Fatalf("contract = %+v, %v", contract, err)
			}
		})
	}
	_, _, err := technicalRoute(rpc.TechnicalParams{Market: "mars"})
	if err == nil || !strings.Contains(err.Error(), `unsupported technical market "mars"`) || !strings.Contains(err.Error(), "hk, sg") {
		t.Fatalf("unknown market = %v", err)
	}
}

// The shortcuts stay out of the contract normaliser order preview shares: an
// order names the listing by its exchange or by contract id, and this read
// widens nothing a broker write accepts.
func TestOrderContractNormaliserStillRefusesTheListingMarkets(t *testing.T) {
	for _, market := range []string{"hk", "sg"} {
		if _, _, _, err := normaliseStockQuoteContract(rpc.ContractParams{Symbol: "700", Market: market}); err == nil {
			t.Fatalf("market %s reached the shared contract normaliser", market)
		}
	}
}

// A quote's history fallback reads the contract the quote named, by its contract
// id: the fill quote and the display know the listing only that way, and with no
// id the read would look the stock up on SMART, which IBKR refuses for SEHK and SGX.
func TestQuoteHistoryKeepsTheQuotesContractID(t *testing.T) {
	c := quoteHistoricalContract(&rpc.Quote{Symbol: "700", Contract: rpc.ContractParams{ConID: 900700, Symbol: "700", SecType: "STK", Exchange: "SMART", Currency: "HKD"}})
	if c.ConID != 900700 {
		t.Fatalf("history contract = %+v, want the quote's contract id", c)
	}
}
