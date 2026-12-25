// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"slices"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The broker lists a currency pair one way round only: EUR.USD, never
// USD.EUR. A rate series is asked for as the pair exists, and a close is
// turned over when the pair runs the other way to the conversion.

// A USD account holding a EUR line reads EUR.USD, whose closes are already
// the dollars one euro buys.
func TestMandateRateSeriesForAUSDBaseHoldingEUR(t *testing.T) {
	pos := &rpc.PositionsResult{Stocks: []rpc.PositionView{{Symbol: "SYNB", SecType: "STK", ConID: 9002, Currency: "EUR", Quantity: 10}}}
	needs := mandateHistoryNeeds(pos, "USD", nil)
	i := slices.IndexFunc(needs, func(n mandatebook.SeriesNeed) bool { return n.Key == "fx:EUR" })
	if i < 0 {
		t.Fatalf("no rate series asked for: %+v", needs)
	}
	want := rpc.ContractParams{Symbol: "EUR", SecType: "CASH", Currency: "USD", Exchange: "IDEALPRO"}
	if needs[i].Contract != want {
		t.Fatalf("a USD account holding EUR asks for %s.%s; the broker lists EUR.USD only", needs[i].Contract.Symbol, needs[i].Contract.Currency)
	}
	series := mandateTestSeries("fx:EUR", 0.08, 9, 0)
	series.Contract = needs[i].Contract
	series.Key = mandatebook.BindNeed(needs[i]).Key
	for j := range series.Closes {
		series.Closes[j] = 1.25
	}
	if got := mandatebook.SeriesInput(series, mandateTestNow).Closes[0]; got != 1.25 {
		t.Fatalf("one euro reads as %v dollars on an EUR.USD close of 1.25, want 1.25", got)
	}

	// The order book asks for the same series as the positions read.
	srv := &Server{now: mandateTestNow.UTC}
	if err := srv.saveMandateSeries(t.Context(), series); err != nil {
		t.Fatal(err)
	}
	if got := srv.mandateHistoryForNeed(t.Context(), mandateFXNeed("USD", "EUR")); got == nil {
		t.Fatal("the kept EUR.USD series is not found for a USD account's EUR order")
	}
}

// A EUR account holding a USD line keeps the request it always made, key
// included, so the series it has kept stay in use; its closes (dollars per
// euro) are turned over to euros per dollar.
func TestMandateRateSeriesForAEURBaseHoldingUSDIsUnchanged(t *testing.T) {
	old := mandatebook.SeriesNeed{Key: "fx:USD", Contract: rpc.ContractParams{Symbol: "EUR", SecType: "CASH", Currency: "USD", Exchange: "IDEALPRO"}}
	now := mandateFXNeed("EUR", "USD")
	if now.Contract != old.Contract || mandatebook.BindNeed(now).Key != mandatebook.BindNeed(old).Key {
		t.Fatalf("the EUR account's rate request changed: %+v (key %s), was %+v (key %s)", now.Contract, mandatebook.BindNeed(now).Key, old.Contract, mandatebook.BindNeed(old).Key)
	}
	series := mandateTestSeries("fx:USD", 0.08, 9, 0)
	series.Key = mandatebook.BindNeed(now).Key
	for j := range series.Closes {
		series.Closes[j] = 1.25
	}
	if got := mandatebook.SeriesInput(series, mandateTestNow).Closes[0]; got != 0.8 {
		t.Fatalf("one dollar reads as %v euros on an EUR.USD close of 1.25, want 0.8", got)
	}
	// A pair outside the listed majors is asked for as before.
	if got := mandateFXNeed("EUR", "SEK").Contract; got.Symbol != "EUR" || got.Currency != "SEK" {
		t.Fatalf("EUR account holding SEK asks for %s.%s, was EUR.SEK", got.Symbol, got.Currency)
	}
}

// A signal line listed in USD and measured in EUR reads EUR.USD and divides;
// one listed in GBP and measured in USD reads GBP.USD and multiplies, as
// before.
func TestSignalRateForAUSDLineMeasuredInEUR(t *testing.T) {
	need := strategyFXNeed("fund", "USD", "EUR")
	if need.Contract.Symbol != "EUR" || need.Contract.Currency != "USD" {
		t.Fatalf("a USD line measured in EUR asks for %s.%s; the broker lists EUR.USD only", need.Contract.Symbol, need.Contract.Currency)
	}
	series := func(n mandatebook.SeriesNeed) *mandatebook.CloseSeries {
		return &mandatebook.CloseSeries{Key: n.Key, Contract: n.Contract, Dates: []string{"2026-09-29", "2026-09-30"}, Closes: []float64{1.25, 1.25}}
	}
	if rate, ok := strategyRateOn(series(need), "USD", "2026-09-30"); !ok || rate != 0.8 {
		t.Fatalf("one dollar measures as %v euros (found %t) on an EUR.USD close of 1.25, want 0.8", rate, ok)
	}
	if got := strategyFXPair(need); got != "EUR.USD" {
		t.Fatalf("the hold names the pair %s, the series read is EUR.USD", got)
	}

	old := mandatebook.SeriesNeed{Key: need.Key[:len(need.Key)-len("USDEUR")] + "GBPUSD", Contract: rpc.ContractParams{Symbol: "GBP", SecType: "CASH", Currency: "USD", Exchange: "IDEALPRO"}}
	same := strategyFXNeed("fund", "GBP", "USD")
	if same.Contract != old.Contract || mandatebook.BindNeed(same).Key != mandatebook.BindNeed(old).Key {
		t.Fatalf("the GBP line's rate request changed: %+v, was %+v", same, old)
	}
	if rate, ok := strategyRateOn(series(same), "GBP", "2026-09-30"); !ok || rate != 1.25 {
		t.Fatalf("one pound measures as %v dollars (found %t) on a GBP.USD close of 1.25, want 1.25", rate, ok)
	}
}

// A signal line's pair outside the listed majors is asked for as it always
// was, listing currency first, under the same stored key: nothing here knows
// which way round the broker lists it, and a kept series must stay in use.
func TestSignalRateOutsideTheMajorsIsAskedAsBefore(t *testing.T) {
	for _, pair := range [][2]string{{"EUR", "SEK"}, {"USD", "HKD"}, {"SEK", "EUR"}} {
		need := strategyFXNeed("fund", pair[0], pair[1])
		old := mandatebook.SeriesNeed{Key: need.Key, Contract: rpc.ContractParams{Symbol: pair[0], SecType: "CASH", Currency: pair[1], Exchange: "IDEALPRO"}}
		if need.Contract != old.Contract || mandatebook.BindNeed(need).Key != mandatebook.BindNeed(old).Key {
			t.Fatalf("a %s line measured in %s asks for %s.%s, was %s.%s", pair[0], pair[1], need.Contract.Symbol, need.Contract.Currency, pair[0], pair[1])
		}
		series := &mandatebook.CloseSeries{Key: need.Key, Contract: need.Contract, Dates: []string{"2026-09-29", "2026-09-30"}, Closes: []float64{11.5, 11.5}}
		if rate, ok := strategyRateOn(series, pair[0], "2026-09-30"); !ok || rate != 11.5 {
			t.Fatalf("%s.%s at 11.5 converts one %s at %v (found %t), want 11.5 as before", pair[0], pair[1], pair[0], rate, ok)
		}
	}
}
