// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package gammazero estimates the dealer zero-gamma level of SPY and SPX.
//
// Service owns the feature: it fans out over the option chains through the
// gateway connector, combines the two indices, judges the result's quality and
// serves the last good one while a newer one computes behind it. It decides
// when a compute is due from the options session and the age of what it holds,
// and persists through gammastore. The daemon binds it with Deps, starts it
// after the first handshake and stops it by cancelling its lifetime context.
//
// The chain recorder reuses the fan-out's reading of a refused option line
// (ClassifyLegFailure). The method is in docs/docs/internals/regime-
// dashboard.md, the cache's rules in docs/docs/internals/gamma-cache.md.
package gammazero
