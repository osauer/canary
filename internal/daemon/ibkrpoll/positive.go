// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkrpoll

// Positive returns a cached tick as a row carries it: a pointer to its own copy
// when v > 0, nil otherwise, since the cache holds zero for a value that never
// came.
func Positive[T int | int64 | float64](v T) *T {
	if v > 0 {
		x := v
		return &x
	}
	return nil
}
