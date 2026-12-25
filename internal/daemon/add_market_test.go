// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestRoundCallQuantityPreservesSmallLotsAndRoundsBothDirections(t *testing.T) {
	for n, want := range map[int]int{0: 0, 1: 1, 2: 2, 3: 5, 6: 5, 7: 5, 8: 10, 9: 10, 10: 10, 12: 10, 13: 15} {
		if got := roundCallQuantity(n); got != want {
			t.Fatalf("%d -> %d, want %d", n, got, want)
		}
	}
}

func TestAddMarketStockCurrencyDoesNotEnableForeignCalls(t *testing.T) {
	for _, tc := range []struct {
		currency string
		discover bool
		allowed  bool
	}{{"EUR", false, true}, {"JPY", false, true}, {"USD", true, true}, {"EUR", true, false}, {"usd", false, false}, {"", false, false}} {
		p := rpc.AddMarketParams{Underlying: rpc.ContractParams{ConID: 10001, Symbol: "SYNX", SecType: "STK", Exchange: "SMART", Currency: tc.currency}, Discover: tc.discover}
		raw, _ := json.Marshal(p)
		_, err := (&Server{}).handleAddMarket(t.Context(), &rpc.Request{Params: raw})
		// A zero server has no broker. Allowed identities reach that explicit boundary;
		// unsupported call currencies must fail validation before any broker access.
		if got := errors.Is(err, ibkr.ErrIBKRUnavailable); got != tc.allowed {
			t.Fatalf("currency=%s discover=%v allowed=%v: %v", tc.currency, tc.discover, tc.allowed, err)
		}
	}
}

// Add market keeps the route a resolved listing came back with, so a Hong Kong
// share can be read again on SEHK. A US dollar stock still comes on SMART.
func TestAddMarketAcceptsAListingsOwnExchangeOutsideUSDollars(t *testing.T) {
	for _, tc := range []struct {
		exchange, currency string
		allowed            bool
	}{{"SEHK", "HKD", true}, {"SGX", "SGD", true}, {"SMART", "HKD", true}, {"ARCA", "USD", false}, {"", "HKD", false}} {
		p := rpc.AddMarketParams{Underlying: rpc.ContractParams{ConID: 10001, Symbol: "SYNX", SecType: "STK", Exchange: tc.exchange, Currency: tc.currency}}
		raw, _ := json.Marshal(p)
		_, err := (&Server{}).handleAddMarket(t.Context(), &rpc.Request{Params: raw})
		if got := errors.Is(err, ibkr.ErrIBKRUnavailable); got != tc.allowed {
			t.Fatalf("%s %s allowed=%v: %v", tc.exchange, tc.currency, tc.allowed, err)
		}
	}
}
