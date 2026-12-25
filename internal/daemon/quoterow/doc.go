// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package quoterow turns what the broker sent about one contract into a quote
// row: the ticks and daily bars it fills in, the price it selects and that
// price's clock, how good, how old and how firm it is, and the market session
// it belongs to.
package quoterow
