// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderprice

import (
	"math"
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
)

func tick(price float64) float64 {
	if price < 1 {
		return 0.0001
	}
	return 0.01
}

// US option exchanges enforce minimum price variations in bands: $0.01 below
// $3.00 and $0.05 at/above for penny-program classes, coarser for the rest.
// Contract-details MinTick is the cross-venue minimum (the penny grid), so it
// alone under-rounds above the band boundary — broker error 110 at WhatIf.
const (
	pennyBandCeiling = 3.00
	coarseOptionTick = 0.05
)

// LimitTick returns the price grid a patient-limit draft must land on.
// Stocks keep the static grid. Options step on the banded MPV grid above:
// $0.05 at/above $3.00 unless the live tape proves the class quotes pennies
// there, never finer than $0.01, and never finer than the broker-reported
// MinTick. The broker's per-route market rule (Connector.OrderPriceIncrements,
// read by the add and setup paths) would be the precise per-class source;
// this function does not read it, so this conservative band keeps drafts on
// the enforceable grid and broker WhatIf stays the fail-closed backstop.
func LimitTick(contract rpc.ContractParams, quote rpc.OrderQuoteSnapshot, mid float64) float64 {
	if strings.ToUpper(strings.TrimSpace(contract.SecType)) != "OPT" {
		return tick(mid)
	}
	tick := 0.01
	if mid >= pennyBandCeiling && !quoteProvesPennyIncrements(quote) {
		tick = coarseOptionTick
	}
	return max(tick, contract.MinTick)
}

// quoteProvesPennyIncrements reports whether the live tape shows the venue
// accepting penny option prices at/above the band boundary: a bid or ask
// at/above $3.00 sitting off the nickel grid can only print for a class
// quoting pennies at that level. Quote sides below $3.00 prove nothing —
// penny-program classes quote pennies there yet still step $0.05 above.
func quoteProvesPennyIncrements(quote rpc.OrderQuoteSnapshot) bool {
	for _, side := range []*float64{quote.Bid, quote.Ask} {
		if side == nil || *side < pennyBandCeiling {
			continue
		}
		// Wire quotes arrive float32-truncated (19.05 reads back as
		// 19.049999...): snap to the penny grid before testing nickel
		// alignment, or the noise itself reads as penny proof.
		cents := math.Round(*side * 100)
		if math.Mod(cents, 5) != 0 {
			return true
		}
	}
	return false
}

func Round(price float64) float64 {
	return math.Round(price*10000) / 10000
}

func StopTick(contract rpc.ContractParams, price float64) float64 {
	// Prefer the broker-reported venue increment (MiFID-banded grids on
	// Xetra make the static 0.01 wrong for e.g. EUR names above €100 —
	// broker error 110 at WhatIf/place). Zero means unresolved: fall back
	// to the static US-style grid and let WhatIf fail closed.
	if contract.MinTick > 0 {
		return contract.MinTick
	}
	switch strings.ToUpper(strings.TrimSpace(contract.SecType)) {
	case "STK", "ETF":
		return 0.01
	default:
		return tick(price)
	}
}

func CeilToTick(price, tick float64) float64 {
	if tick <= 0 {
		return Round(price)
	}
	return Round(math.Ceil((price-1e-9)/tick) * tick)
}

func FloorToTick(price, tick float64) float64 {
	if tick <= 0 {
		return Round(price)
	}
	return Round(math.Floor((price+1e-9)/tick) * tick)
}

func RoundStop(action string, price float64, contract rpc.ContractParams) float64 {
	tick := StopTick(contract, price)
	if strings.EqualFold(action, rpc.OrderActionBuy) {
		return CeilToTick(price, tick)
	}
	return FloorToTick(price, tick)
}

func TrailStart(action string, reference, trailAbs float64, contract rpc.ContractParams) float64 {
	if reference <= 0 || trailAbs <= 0 {
		return 0
	}
	if strings.EqualFold(action, rpc.OrderActionBuy) {
		return RoundStop(action, reference+trailAbs, contract)
	}
	return RoundStop(action, max(reference-trailAbs, 0.0001), contract)
}

// TickBeforeQuote is the grid a queued price lands on before a live quote
// exists: an option's nickel grid from $3.00, else the patient-limit grid,
// never finer than the broker's minimum tick.
func TickBeforeQuote(contract rpc.ContractParams, price float64) float64 {
	tick := tick(price)
	if strings.EqualFold(strings.TrimSpace(contract.SecType), "OPT") {
		tick = 0.01
		if price >= pennyBandCeiling {
			tick = coarseOptionTick
		}
	}
	return max(tick, contract.MinTick)
}
