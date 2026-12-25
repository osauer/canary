// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"math"

	"github.com/osauer/canary/v5/internal/daemon/gammastore"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// ClassNames lists the trading classes of one expiry.
func ClassNames(entries []ibkrlib.ExpiryClassedStrikes) []string {
	classes := make([]string, 0, len(entries))
	for _, entry := range entries {
		classes = append(classes, entry.TradingClass)
	}
	return classes
}

// GenericRows is a generic strike grid of step, width either side of
// the grid strike nearest centre, for an expiry whose listed strikes could
// not be read. The row at atm is marked is_atm.
func GenericRows(atm, step, centre float64, width int) []rpc.ChainStrike {
	mid := math.Round(centre/step) * step
	rows := make([]rpc.ChainStrike, 0, 2*width+1)
	for offset := -width; offset <= width; offset++ {
		strike := mid + float64(offset)*step
		if strike <= 0 {
			continue
		}
		rows = append(rows, rpc.ChainStrike{Strike: strike, IsATM: math.Abs(strike-atm) < step/2})
	}
	return rows
}

// RowsAroundSpot takes width listed strikes either side of the
// one nearest spot.
func RowsAroundSpot(strikes []float64, spot float64, width int) []rpc.ChainStrike {
	return RowsAround(strikes, spot, spot, width)
}

// RowsAround takes width listed strikes either side of the one
// nearest centre (fewer at the edge of the listing, made up on the other
// side). is_atm marks the strike nearest spot, when it is in the window.
func RowsAround(strikes []float64, spot, centre float64, width int) []rpc.ChainStrike {
	clean := gammastore.SortedStrikes(strikes)
	if len(clean) == 0 {
		return nil
	}
	center := closestIndex(clean, centre)
	atm := closestIndex(clean, spot)
	count := min(2*width+1, len(clean))
	start := max(center-width, 0)
	end := start + count
	if end > len(clean) {
		end = len(clean)
		start = max(0, end-count)
	}
	rows := make([]rpc.ChainStrike, 0, end-start)
	for idx := start; idx < end; idx++ {
		rows = append(rows, rpc.ChainStrike{Strike: clean[idx], IsATM: idx == atm})
	}
	return rows
}

func closestIndex(strikes []float64, spot float64) int {
	best := 0
	bestDist := math.Abs(strikes[0] - spot)
	for i, strike := range strikes[1:] {
		d := math.Abs(strike - spot)
		if d < bestDist {
			best = i + 1
			bestDist = d
		}
	}
	return best
}
