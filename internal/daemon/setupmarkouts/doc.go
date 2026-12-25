// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package setupmarkouts keeps the entry markouts: for every fill of an order
// Canary placed, what a displayed quote said it was worth 30 regular-session
// minutes later and at the next close. It says when a fill's targets fall, what
// a quote must show to resolve one, and holds the schedule in daemon.db.
//
// A target whose quote falls short is missing with the first failing reason,
// never a zero, a midpoint or a later quote. The part reads no quote itself.
package setupmarkouts
