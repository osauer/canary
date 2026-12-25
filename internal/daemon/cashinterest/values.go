// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashinterest

import (
	"math"
	"strings"
)

func normCcy(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func cloneFloat64Ptr(in *float64) *float64 {
	if in == nil {
		return nil
	}
	return new(*in)
}
