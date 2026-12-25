// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package rulefacts measures the held book and the account the way the trading
// rulebook reads them: each name with its shares, option legs and exposure in
// base currency, the net liquidation held outside that currency, and the risk
// capital, and what of the book and the watchlist a portfolio target is judged
// on. It turns the daemon's snapshots into the inputs of internal/risk,
// where the rules are.
//
// What a snapshot does not say stays missing: a leg without a price or an FX
// rate is never filled in, and an exposure that lacks one is marked
// incomplete.
package rulefacts
