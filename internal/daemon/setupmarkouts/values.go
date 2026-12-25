// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setupmarkouts

import "math"

func positiveFinite(v float64) bool { return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) }

func cloneFloat64Ptr(in *float64) *float64 {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}
