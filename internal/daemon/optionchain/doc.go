// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package optionchain reads an option chain for a person to look at: it admits
// each leg to a market-data line under one shared ceiling, keeps what the legs
// delivered, places the strikes around the spot and says what the chain is fit
// for.
package optionchain
