// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package levelreplay says which sessions a level replay covers and what its
// result shows.
//
// Sessions come from the exchange calendar, or from the index's recorded bars
// for a period the calendar does not cover. The replay itself is in
// internal/edge; Look runs it for one look length and Method states its rules
// beside the figures.
package levelreplay
