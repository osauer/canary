// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// A price below a dollar steps on the sub-penny grid; the dollar itself is on
// the penny grid.
func TestPriceTickChangesAtOneDollar(t *testing.T) {
	for _, c := range []struct{ price, want float64 }{{0, 0.0001}, {0.9999, 0.0001}, {1, 0.01}, {250, 0.01}} {
		if got := priceTick(c.price); got != c.want {
			t.Errorf("priceTick(%v) = %v, want %v", c.price, got, c.want)
		}
	}
}

func TestPatientLimitTickBandEdge(t *testing.T) {
	side := func(v float64) *float64 { return &v }
	opt := rpc.ContractParams{SecType: " opt "}
	nickel := rpc.OrderQuoteSnapshot{Bid: side(3.05), Ask: side(3.15)}
	for _, c := range []struct {
		name     string
		contract rpc.ContractParams
		quote    rpc.OrderQuoteSnapshot
		mid      float64
		want     float64
	}{
		{"just under the band", opt, nickel, 2.9999, 0.01},
		{"on the band", opt, nickel, 3, 0.05},
		{"above the band", opt, nickel, 9, 0.05},
		{"no quote proves nothing", opt, rpc.OrderQuoteSnapshot{}, 3, 0.05},
		{"a penny bid at the band proves pennies", opt, rpc.OrderQuoteSnapshot{Bid: side(3.01), Ask: side(3.05)}, 3, 0.01},
		{"a penny ask proves pennies", opt, rpc.OrderQuoteSnapshot{Bid: side(3), Ask: side(3.07)}, 3, 0.01},
		{"a penny side below the band proves nothing", opt, rpc.OrderQuoteSnapshot{Bid: side(2.99), Ask: side(3.05)}, 3, 0.05},
		{"float32 noise on a nickel proves nothing", opt, rpc.OrderQuoteSnapshot{Bid: side(float64(float32(19.05))), Ask: side(float64(float32(19.15)))}, 19.1, 0.05},
		{"a coarser venue tick holds under the band", rpc.ContractParams{SecType: "OPT", MinTick: 0.1}, nickel, 2, 0.1},
		{"a coarser venue tick holds above it", rpc.ContractParams{SecType: "OPT", MinTick: 0.1}, nickel, 5, 0.1},
		{"a finer venue tick does not", rpc.ContractParams{SecType: "OPT", MinTick: 0.0001}, nickel, 5, 0.05},
		{"a stock keeps the static grid whatever its venue tick", rpc.ContractParams{SecType: "STK", MinTick: 0.2}, nickel, 5, 0.01},
		{"a stock under a dollar", rpc.ContractParams{SecType: "STK"}, nickel, 0.5, 0.0001},
	} {
		if got := patientLimitTick(c.contract, c.quote, c.mid); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestTrailMinimumTickPrefersTheVenue(t *testing.T) {
	for _, c := range []struct {
		name     string
		contract rpc.ContractParams
		price    float64
		want     float64
	}{
		{"the venue's own tick", rpc.ContractParams{SecType: "STK", MinTick: 0.05}, 120, 0.05},
		{"the venue's own tick on an option", rpc.ContractParams{SecType: "OPT", MinTick: 0.1}, 0.5, 0.1},
		{"a stock under a dollar stays on pennies", rpc.ContractParams{SecType: " stk "}, 0.5, 0.01},
		{"an ETF under a dollar stays on pennies", rpc.ContractParams{SecType: "ETF"}, 0.5, 0.01},
		{"an option under a dollar", rpc.ContractParams{SecType: "OPT"}, 0.9999, 0.0001},
		{"an option at a dollar", rpc.ContractParams{SecType: "OPT"}, 1, 0.01},
	} {
		if got := trailMinimumTick(c.contract, c.price); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A price on the grid stays where it is in both directions, float noise
// included; anything off it moves a whole tick, and half a tick is no
// exception.
func TestPriceToTickRoundsOneWay(t *testing.T) {
	for _, c := range []struct{ price, tick, up, down float64 }{
		{10.05, 0.05, 10.05, 10.05},
		{10.075, 0.05, 10.1, 10.05},
		{10.051, 0.05, 10.1, 10.05},
		{10.099, 0.05, 10.1, 10.05},
		{0.1 + 0.2, 0.1, 0.3, 0.3},
		{0.3 - 1e-10, 0.1, 0.3, 0.3},
		{0.3 + 1e-10, 0.1, 0.3, 0.3},
		{0.3 + 1e-8, 0.1, 0.4, 0.3},
		{0.3 - 1e-8, 0.1, 0.3, 0.2},
		{0.00015, 0.0001, 0.0002, 0.0001},
		// Without a tick a price keeps four decimals, to the nearest.
		{1.00004, 0, 1, 1},
		{1.00006, 0, 1.0001, 1.0001},
		{1.00006, -1, 1.0001, 1.0001},
	} {
		if got := ceilPriceToTick(c.price, c.tick); got != c.up {
			t.Errorf("ceilPriceToTick(%v, %v) = %v, want %v", c.price, c.tick, got, c.up)
		}
		if got := floorPriceToTick(c.price, c.tick); got != c.down {
			t.Errorf("floorPriceToTick(%v, %v) = %v, want %v", c.price, c.tick, got, c.down)
		}
	}
}

func TestRoundPriceKeepsFourDecimals(t *testing.T) {
	for _, c := range []struct{ price, want float64 }{{1.23454, 1.2345}, {1.23456, 1.2346}, {-1.23456, -1.2346}, {0.00004, 0}, {0.5, 0.5}} {
		if got := roundPrice(c.price); got != c.want {
			t.Errorf("roundPrice(%v) = %v, want %v", c.price, got, c.want)
		}
	}
}

// A stop is rounded away from the market: a buy stop up, every other stop
// down.
func TestStopPriceRoundsAwayFromTheMarket(t *testing.T) {
	nickel := rpc.ContractParams{SecType: "OPT", MinTick: 0.05}
	for _, c := range []struct {
		action string
		want   float64
	}{{rpc.OrderActionBuy, 4.1}, {"buy", 4.1}, {rpc.OrderActionSell, 4.05}, {"sell", 4.05}, {"", 4.05}} {
		if got := roundStopPriceForContract(c.action, 4.07, nickel); got != c.want {
			t.Errorf("roundStopPriceForContract(%q) = %v, want %v", c.action, got, c.want)
		}
		if got := roundStopPriceForContract(c.action, 4.05, nickel); got != 4.05 {
			t.Errorf("roundStopPriceForContract(%q) moved a price on the grid to %v", c.action, got)
		}
	}
}

func TestTrailingStopStartsOneTrailFromTheReference(t *testing.T) {
	stock := rpc.ContractParams{SecType: "STK"}
	for _, c := range []struct {
		name             string
		action           string
		reference, trail float64
		contract         rpc.ContractParams
		want             float64
	}{
		{"a sell stop rests below, rounded down", rpc.OrderActionSell, 100, 2.505, stock, 97.49},
		{"a buy stop rests above, rounded up", rpc.OrderActionBuy, 100, 2.505, stock, 102.51},
		{"the venue tick decides", rpc.OrderActionSell, 100, 2.5, rpc.ContractParams{SecType: "STK", MinTick: 0.2}, 97.4},
		{"a buy on the venue tick", rpc.OrderActionBuy, 100, 2.5, rpc.ContractParams{SecType: "STK", MinTick: 0.2}, 102.6},
		{"a trail wider than the price stops at the smallest option price", rpc.OrderActionSell, 1, 5, rpc.ContractParams{SecType: "OPT"}, 0.0001},
		{"and at nothing on a stock's penny grid", rpc.OrderActionSell, 1, 5, stock, 0},
		{"no reference", rpc.OrderActionSell, 0, 1, stock, 0},
		{"no trail", rpc.OrderActionBuy, 100, 0, stock, 0},
		{"a negative trail", rpc.OrderActionSell, 100, -1, stock, 0},
	} {
		if got := trailingStopInitialPriceForContract(c.action, c.reference, c.trail, c.contract); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Before a live quote exists nothing proves pennies, so an option from three
// dollars on steps in nickels.
func TestQueuedPriceTickBeforeAQuote(t *testing.T) {
	for _, c := range []struct {
		name     string
		contract rpc.ContractParams
		price    float64
		want     float64
	}{
		{"an option just under the band", rpc.ContractParams{SecType: "OPT"}, 2.9999, 0.01},
		{"an option on the band", rpc.ContractParams{SecType: " opt "}, 3, 0.05},
		{"an option under a dollar never steps finer than a penny", rpc.ContractParams{SecType: "OPT"}, 0.5, 0.01},
		{"a coarser venue tick holds", rpc.ContractParams{SecType: "OPT", MinTick: 0.1}, 3, 0.1},
		{"a finer venue tick does not", rpc.ContractParams{SecType: "OPT", MinTick: 0.001}, 3, 0.05},
		{"a stock under a dollar", rpc.ContractParams{SecType: "STK"}, 0.5, 0.0001},
		{"a stock on a coarser venue tick", rpc.ContractParams{SecType: "STK", MinTick: 0.2}, 50, 0.2},
	} {
		if got := queuedPriceTick(c.contract, c.price); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
