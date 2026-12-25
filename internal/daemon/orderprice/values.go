// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderprice

func cloneFloat64Ptr(in *float64) *float64 {
	if in == nil {
		return nil
	}
	return new(*in)
}
