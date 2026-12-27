// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build unix

package worklist

import (
	"runtime"
	"syscall"
)

// processUsage returns the processor seconds this process has used and the
// most memory it has held, as the system counts them.
func processUsage() (cpuSeconds float64, peakBytes int64, ok bool) {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0, 0, false
	}
	seconds := func(tv syscall.Timeval) float64 { return float64(tv.Sec) + float64(tv.Usec)/1e6 }
	peak := int64(ru.Maxrss)
	if runtime.GOOS != "darwin" {
		peak *= 1024 // kilobytes everywhere but macOS
	}
	return seconds(ru.Utime) + seconds(ru.Stime), peak, true
}
