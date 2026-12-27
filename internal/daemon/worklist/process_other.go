// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build !unix

package worklist

// processUsage is unavailable where the system has no getrusage.
func processUsage() (cpuSeconds float64, peakBytes int64, ok bool) { return 0, 0, false }
