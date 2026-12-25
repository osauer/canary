// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"strings"
)

// normCcy normalises a currency code: uppercase, trimmed. Centralises the
// ~18 inlined `strings.ToUpper(strings.TrimSpace(...))` calls in handlers.go
// that had already drifted (e.g. handlers.go:622 vs handlers.go:1107).
func normCcy(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

// normSym is normCcy aliased for symbol normalisation — same rule, but the
// call site reads clearer.
func normSym(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

func finiteProtectionOptionPolicyValue(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

func nonEmptyString(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}
