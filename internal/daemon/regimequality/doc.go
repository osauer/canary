// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package regimequality says in words what is stale or missing in a regime
// reading: its clusters, its authority and the zero-gamma result it carries. It
// describes a reading and never changes one.
//
// It stands above regimecore, which scores the clusters, and gammazero, which
// makes the zero-gamma result. regimecore cannot take it in: gammazero's tests
// import regimecore, so the import back would be a cycle.
package regimequality
