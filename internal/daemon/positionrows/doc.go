// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package positionrows completes the rows of held positions and adds them up:
// base-currency values, day changes, the warnings a doubtful row carries, the
// book's totals and one group per underlying. A row without a rate leaves a
// base total unknown, never too small.
package positionrows
