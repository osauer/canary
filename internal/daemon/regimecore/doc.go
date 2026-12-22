// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package regimecore scores the market regime. It classifies each indicator
// into a band, applies streaks, hysteresis and freshness, and combines the
// rows into the composite, summary and warnings the daemon serves.
//
// It also owns the caches the score rests on: broker history, official public
// series and the one last-good snapshot document in daemon.db. The daemon
// fetches broker data and decides when to refresh. The rules are in internal-
// docs/design/regime-calibration.md.
package regimecore
