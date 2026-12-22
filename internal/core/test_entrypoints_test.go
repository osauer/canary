// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package core

// Short forms of production entry points that only tests call. They live
// here so the shipped package holds nothing production cannot reach.

// Guard returns the data guards' reasons to hold an ok signal: a volatility
// outside SigmaMin..SigmaMax, or a daily move beyond JumpPct that SPY's move
// over the two US sessions spanning it does not show at half the size and
// the same sign. IBCF closes at 17:30 CET, before the US close, so its day
// runs from the previous session's 17:30 to its own: the US close before
// the previous session to the first US close on or after its own day
// spans it (review S5). GuardWith names the corroborating series.
func Guard(sig Signal, w Window, index Series) []string {
	return GuardWith(sig, w, index, "SPY")
}
