// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import (
	"math"
	"strings"
)

func normSym(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

func normCcy(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

func nonEmptyString(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func positiveFinite(v float64) bool { return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) }
