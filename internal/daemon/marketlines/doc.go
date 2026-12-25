// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package marketlines shares the broker's market-data lines: one line per
// instrument however many readers want it, its ticks sent to those that
// stream, its release when the last reader leaves and its end when the broker
// session it was opened in is gone.
package marketlines
