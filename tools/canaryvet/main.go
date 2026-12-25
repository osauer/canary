// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Canaryvet is Canary's incremental go vet plugin (-vettool). Because it runs
// through unitchecker under `go vet`, Go caches per-package results and
// cross-package analysis.Facts in GOCACHE, keeping inner-loop checks sub-second.
package main

import "golang.org/x/tools/go/analysis/unitchecker"

func main() {
	unitchecker.Main(
		ArchLayerAnalyzer,
		WallClockAnalyzer,
		CheckLocksAnalyzer,
		JunkDrawerAnalyzer,
		DomainSafetyAnalyzer,
	)
}
