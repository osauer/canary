// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"strings"
)

// ptrIfPos returns &v when v > 0 (using ordered comparison) and nil
// otherwise. Replaces ~80 instances of `if x > 0 { v := x; row.X = &v }`
// across handlers.go and subs.go. The fresh-local pattern is preserved so
// callers don't share storage across rows.
func ptrIfPos[T int | int64 | float64](v T) *T {
	if v > 0 {
		x := v
		return &x
	}
	return nil
}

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
