// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package holdings values the held positions in the account's base currency and
// adds them up: it completes the currency ledger the rates come from, fills the
// rows, marks the doubtful ones and builds the book's totals, one group per
// underlying and the tables by asset class and GICS sector, with index funds
// spread over their published weights. What has no rate stays unknown and is
// named, a stock no source classifies is unclassified, and a total that lacks a
// row is never served as the whole.
package holdings
