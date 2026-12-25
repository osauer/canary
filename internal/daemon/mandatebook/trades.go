// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import (
	"slices"

	"github.com/osauer/canary/v5/internal/mandate"
)

// WithTrades is the input with each traded contract's quantity
// moved by its change. Two legs of one contract are summed by the
// simulation, so the change lands on the first.
func WithTrades(in mandate.Input, trades map[int]float64) mandate.Input {
	in.Legs = slices.Clone(in.Legs)
	for conID, change := range trades {
		id := ContractLegID(conID)
		if i := slices.IndexFunc(in.Legs, func(l mandate.Leg) bool { return l.ID == id }); i >= 0 {
			in.Legs[i].Quantity += change
		}
	}
	return in
}
