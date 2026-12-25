// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package quotes says what one contract trades at and how far to trust it. It
// takes a brief look at a symbol or fills a row from the broker's ticks and
// daily bars, selects the price and that price's clock, judges whether it is
// firm, delayed or stale against the market's session, and remembers what the
// broker answered for as long as the answer stays usable. A close is never
// served as a live print.
package quotes
