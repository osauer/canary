// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import "testing"

// The contract-details frame says what unit a contract's price is in: 1 for
// its currency, 100 for a London line quoted in pence. The reader keeps it,
// the resolved order contract carries it, and a frame that leaves it out
// reads as not known (0), never as 1.
func TestContractDetailsKeepThePriceMagnifier(t *testing.T) {
	t.Parallel()
	frame := func(magnifier string) []string {
		f := syntheticStockContractDetailsFields(maxClientVersion, "COMMON")
		at := -1
		for i, v := range f {
			if v == "EXCHANGE_CODE" {
				at = i + 1
			}
		}
		if at < 0 || f[at] != "1" {
			t.Fatalf("the synthetic frame has no price magnifier after the valid exchanges: %v", f)
		}
		f[at] = magnifier
		return f
	}
	for _, tc := range []struct {
		sent string
		want int
	}{{"1", 1}, {"100", 100}, {"", 0}} {
		d, ok := parseContractDetailsLite(frame(tc.sent), 41, maxClientVersion)
		if !ok {
			t.Fatalf("magnifier %q: the frame was not read", tc.sent)
		}
		if d.PriceMagnifier != tc.want {
			t.Fatalf("magnifier sent as %q reads %d, want %d", tc.sent, d.PriceMagnifier, tc.want)
		}
		resolved, err := exactOrderContract(Contract{Symbol: d.Symbol, SecType: "STK", Currency: d.Currency, Exchange: "SMART"}, []ContractDetailsLite{*d})
		if err != nil {
			t.Fatalf("magnifier %q: %v", tc.sent, err)
		}
		if resolved.PriceMagnifier != tc.want {
			t.Fatalf("magnifier sent as %q resolves to %d, want %d", tc.sent, resolved.PriceMagnifier, tc.want)
		}
	}
	// Two rows of one contract that disagree about the unit are not one
	// answer.
	a, _ := parseContractDetailsLite(frame("1"), 41, maxClientVersion)
	b, _ := parseContractDetailsLite(frame("100"), 41, maxClientVersion)
	if _, err := exactOrderContract(Contract{Symbol: a.Symbol, SecType: "STK", Currency: a.Currency, Exchange: "SMART"}, []ContractDetailsLite{*a, *b}); err == nil {
		t.Fatal("rows disagreeing on the price magnifier resolved to one contract")
	}
}
