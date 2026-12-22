// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package redact

// Short forms of production entry points that only tests call. They live
// here so the shipped package holds nothing production cannot reach.

// Count is the number of distinct roots on the list.
func (h Holdings) Count() int { return len(h.tickers) }
