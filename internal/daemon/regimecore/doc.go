// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package regimecore reads and scores the market regime. A Reader takes the
// rows from the broker and the public sources. The package classifies each
// indicator into a band, applies streaks, hysteresis and freshness, and
// combines the rows into the composite, summary and warnings the daemon serves.
//
// It also owns the caches the score rests on: broker history, official public
// series and the one last-good snapshot document in daemon.db. What a
// published snapshot leaves behind (streaks, the journal of decisions and the
// receipt that all of it is stored) is recovered here after a crash. The daemon
// hands in the broker connection, builds the gamma row (gammazero stands above
// this package) and decides when to refresh. The rules are in
// internal-docs/design/regime-calibration.md.
package regimecore
