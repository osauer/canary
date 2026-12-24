// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package gammastore persists what the zero-gamma compute needs between runs:
// the last result per scope, the option expiry grid and open interest carried
// from the last observation. It also owns the Black-Scholes arithmetic the
// compute uses, the settlement clock that decides whether stored open interest
// still applies and the reading of a classed expiry grid that the compute and
// the chain reads share. The compute itself is in the daemon.
package gammastore
