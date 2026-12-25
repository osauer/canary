// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package spx computes S&P 500 breadth measurements locally from a validated
// constituent universe and daily closes obtained through the daemon's broker
// connector.
//
// The compute is a sliding window over a stream: for each S&P-500 name
// keep the last 50 daily closes, count names where the most recent
// close is ≥ the window mean, divide by member count, multiply by 100.
// The engine owns refresh concurrency and its in-memory view. Snapshots,
// rolling windows, history, and refreshed membership are kept in daemon.db.
// Embedded membership is the cold fallback.
package spx
