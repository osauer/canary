// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package leveling

import (
	"math"
	"strings"
)

func normCcy(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

func nonEmptyString(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func positiveFinite(v float64) bool { return v > 0 && finite(v) }

func cloneFloat64Ptr(in *float64) *float64 {
	if in == nil {
		return nil
	}
	return new(*in)
}

func cmpFloatDesc(a, b float64) int {
	switch {
	case a > b:
		return -1
	case a < b:
		return 1
	}
	return 0
}
