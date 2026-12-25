// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package broker

// Positive is a figure that means something only above zero, as the seam carries
// it: a pointer to its own copy, nil for the zero a broker sends or a cache
// holds where no value came.
func Positive[T int | int64 | float64](v T) *T {
	if v > 0 {
		x := v
		return &x
	}
	return nil
}
