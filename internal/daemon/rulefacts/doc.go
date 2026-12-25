// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package rulefacts turns the daemon's snapshots of the book into the inputs of
// the trading rulebook, and says of each source whether a rule may rest on it.
//
// What a snapshot does not say stays missing: a leg without a price or an FX
// rate, or a name without a known earnings date, is never filled in. The rules
// themselves are in internal/risk.
package rulefacts
