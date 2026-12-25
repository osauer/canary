// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package holdings values the held positions in the account's base currency and
// adds them up: it completes the currency ledger the rates come from, fills the
// rows, marks the doubtful ones and builds the book's totals and one group per
// underlying. What has no rate stays unknown and is named; a total that lacks a
// row is never served as the whole.
package holdings
