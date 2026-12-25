// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package leveling

import (
	"math"
	"strconv"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/briefview"
)

// Percent is an annual decimal rate as a percentage.
func Percent(r float64) string {
	return strconv.FormatFloat(r*100, 'f', 2, 64) + "%"
}

// Money is an amount with thousands separators and a true
// minus sign; signed adds a plus to a positive balance.
func Money(v float64, ccy string, signed bool) string {
	rounded := math.Round(v)
	text := briefview.Thousands(rounded, 0)
	switch {
	case rounded == 0:
		text = "0"
	case strings.HasPrefix(text, "-"):
		text = "−" + text[1:]
	case signed:
		text = "+" + text
	}
	return strings.TrimSpace(text + " " + ccy)
}

// Cents rounds an amount to cents; CentsUp and
// CentsDown round against the owner, so an amount paid at most never
// reads lower and one received or kept at least never reads higher.
func Cents(v float64) float64 { return math.Round(v*100) / 100 }

func CentsUp(v float64) float64 { return math.Ceil(v*100-1e-6) / 100 }

func CentsDown(v float64) float64 { return math.Floor(v*100+1e-6) / 100 }
