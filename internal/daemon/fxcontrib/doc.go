// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package fxcontrib works out what currency moves contributed to the
// account's value this year.
//
// Build attributes each day from the broker's daily statements and leaves a
// day without a figure when its evidence is missing or disagrees. Backfill
// asks for the daily statements Build still lacks, one at a time, on the
// daemon's shared Flex lane.
package fxcontrib
