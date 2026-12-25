// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package optionchain reads an option chain for a person to look at: the
// expiries with their volatility, or one expiry's strikes with every leg. It
// finds the spot, picks the trading class and the strikes around it, admits
// each leg to a market-data line under one shared ceiling, keeps what the legs
// delivered and says what the chain is fit for.
//
// For a purchase it narrows the chain to the contract to look at: Pick finds,
// per horizon of the policy, the listed strike whose live delta is nearest the
// band's target, and ClassSession says until when the class trades. The
// daemon checks the contract again before anything is previewed.
package optionchain
