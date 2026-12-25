// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package reduction works out what the owner's reduction of held positions
// sells: which lines it may touch, how much of each, and the terms that are
// reviewed before anything is sent.
//
// One line is reduced by a percentage. A sweep reduces the book: NetSweep
// lowers the net dollar delta by cutting only the lines that make it,
// ScopedSweep cuts the same share of every line in scope. A locked holding is
// taken out first, shares that cover short options are never offered, and a
// book that cannot be measured in full is not swept.
//
// Every check that runs between the review and the order, and the order
// itself, stay in the daemon.
package reduction
