// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"testing"
	"time"
)

func TestShowcaseBookCuratedPortfolioAndDefaultIntact(t *testing.T) {
	now := time.Date(2026, time.August, 18, 15, 0, 0, 0, time.UTC)
	def := Default()
	show := ShowcaseBook(now)

	// Default() remains untouched for existing simulator tests.
	if p, ok := def.Position(900001); !ok || p.Quantity != 100 {
		t.Fatalf("Default() SYNA position = %+v, %v; want 100", p, ok)
	}
	if _, ok := def.Position(900701); ok {
		t.Fatal("Default() unexpectedly holds SYNH")
	}

	// Showcase holds multi-currency cash (USD + EUR + negative borrowed HKD) and FX pairs.
	if show.Cash("USD") <= 0 || show.Cash("EUR") <= 0 || show.Cash("HKD") >= 0 {
		t.Fatalf("unexpected showcase cash balances: USD=%v EUR=%v HKD=%v", show.Cash("USD"), show.Cash("EUR"), show.Cash("HKD"))
	}
	if show.fx["EUR"] <= 1.0 || show.fx["HKD"] <= 0 || show.fx["HKD"] >= 0.2 {
		t.Fatalf("unexpected showcase fx rates: %+v", show.fx)
	}

	// Showcase holds oversized SYNA stock, SYNH SEHK lot-100, and SYNX chains.
	if p, ok := show.Position(900001); !ok || p.Quantity != 1200 {
		t.Fatalf("showcase SYNA position = %+v, %v", p, ok)
	}
	if p, ok := show.Position(900701); !ok || p.Quantity != 100 {
		t.Fatalf("showcase SYNH position = %+v, %v", p, ok)
	}

	exps := OptionExpiries(now)
	if id, ok := show.OptionConIDFor(900001, exps[0], 55, "C"); !ok {
		t.Fatal("missing near-expiry SYNA 55C")
	} else if p, ok := show.Position(id); !ok || p.Quantity != 1 {
		t.Fatalf("near-expiry SYNA call position = %+v, %v", p, ok)
	}
	for _, strike := range []float64{110, 120} {
		id, ok := show.OptionConIDFor(900002, exps[3], strike, "P")
		if !ok {
			t.Fatalf("missing SYNB put %v", strike)
		}
		if _, ok := show.Position(id); !ok {
			t.Fatalf("missing SYNB spread leg %v", strike)
		}
	}
	if tc, synxExps, strikes := show.optionChain(900601, "SYNX"); tc == "" || len(synxExps) == 0 || len(strikes) == 0 {
		t.Fatalf("SYNX option chain empty: tc=%q exps=%d strikes=%d", tc, len(synxExps), len(strikes))
	}
	for _, sym := range []string{"SPY", "QQQ", "DIA", "HYG", "SYNC", "SYND"} {
		if _, ok := show.StockConID(sym); !ok {
			t.Fatalf("missing instrument %s", sym)
		}
	}
}
