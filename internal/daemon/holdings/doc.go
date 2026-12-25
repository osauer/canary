// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package holdings values the held positions in the account's base currency and
// adds them up: it fills the rows from the rates it is given, marks the
// doubtful ones and builds the book's totals, one group per underlying and the
// tables by asset class and GICS sector, with index funds spread over their
// published weights. What has no rate stays unknown and is named, a stock no
// source classifies is unclassified, and a total that lacks a row is never
// served as the whole. Protection adds, line by line, how much of the held
// stock a working stop would sell.
package holdings
