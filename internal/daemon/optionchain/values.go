// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import "math"

func positiveFinite(v float64) bool { return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) }
