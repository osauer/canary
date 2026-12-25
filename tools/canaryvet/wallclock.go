// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"go/ast"
	"go/types"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// WallClockAnalyzer forbids direct ambient wall-clock reads (time.Now,
// time.Since, time.Until) inside pure domain packages and clean daemon parts so
// domain decisions take observed timestamps or an injected clock.
//
// Legacy daemon-part files that still read the wall clock are ratcheted down by
// exact count in tools/daemonshape ([clock] in shape-debt.txt); pure-core
// fallback sites are capped below so neither set can grow.
var WallClockAnalyzer = &analysis.Analyzer{
	Name: "wallclock",
	Doc:  "forbid ambient time.Now, time.Since, and time.Until reads in pure domain cores and clean daemon subpackages",
	Run:  runWallClock,
}

var bannedTimeFuncs = map[string]bool{
	"Now":   true,
	"Since": true,
	"Until": true,
}

// legacyPureCoreClockCaps caps the 5 pre-existing zero-time fallbacks in pure
// packages; no pure file may exceed its cap and no other pure file may call
// time.Now, time.Since, or time.Until.
var legacyPureCoreClockCaps = map[string]int{
	"internal/rpc/compact.go":      1,
	"internal/stress/fetch.go":     1,
	"internal/stress/market.go":    1,
	"internal/stress/portfolio.go": 1,
	"internal/stress/stress.go":    1,
}

// legacyDaemonPartClockFiles are the existing daemon-part files whose exact
// per-file call counts are ratcheted down in tools/daemonshape ([clock]). Any
// other file in a daemon part fails immediately in `go vet` / `make check-fast`.
var legacyDaemonPartClockFiles = map[string]bool{
	"alertshadow/composer.go":        true,
	"bondline/directory.go":          true,
	"bondsource/german_bills.go":     true,
	"bondsource/german_cache.go":     true,
	"bondsource/us_bills.go":         true,
	"cashplan/ledger.go":             true,
	"charthistory/reader.go":         true,
	"charthistory/refresh.go":        true,
	"charthistory/store.go":          true,
	"corestore/chart_cache.go":       true,
	"corestore/earnings_events.go":   true,
	"corestore/event_receipt.go":     true,
	"corestore/events.go":            true,
	"corestore/observations.go":      true,
	"corestore/orders.go":            true,
	"corestore/retention.go":         true,
	"corestore/salvage.go":           true,
	"corestore/setup_coverage.go":    true,
	"corestore/state.go":             true,
	"corestore/statements.go":        true,
	"corestore/store.go":             true,
	"corestore/upgrade.go":           true,
	"earnings/cache.go":              true,
	"earnings/releases.go":           true,
	"flexfetch/lane.go":              true,
	"flexstatements/check.go":        true,
	"flexstatements/retain.go":       true,
	"fxrates/store.go":               true,
	"gammastore/gamma_oi_store.go":   true,
	"gammazero/cache.go":             true,
	"gammazero/combine.go":           true,
	"gammazero/compute.go":           true,
	"gammazero/fetch.go":             true,
	"gammazero/option_inputs.go":     true,
	"gammazero/quality.go":           true,
	"gammazero/read.go":              true,
	"gammazero/service.go":           true,
	"holdings/sector_tables.go":      true,
	"ibkrpoll/ibkrpoll.go":           true,
	"marketevents/borrow_fee_ftp.go": true,
	"marketevents/inventory.go":      true,
	"marketevents/options.go":        true,
	"marketlines/marketlines.go":     true,
	"optionchain/expiries.go":        true,
	"optionchain/expiries_read.go":   true,
	"optionchain/fetch.go":           true,
	"optionchain/legs.go":            true,
	"optionchain/lines.go":           true,
	"optionchain/source.go":          true,
	"optionchain/spot.go":            true,
	"orderbook/journal.go":           true,
	"policyfiles/check.go":           true,
	"policyfiles/dir_adopt.go":       true,
	"policyfiles/files.go":           true,
	"policyfiles/rulebook_edit.go":   true,
	"quotes/bars.go":                 true,
	"quotes/brief.go":                true,
	"quotes/price.go":                true,
	"quotes/session.go":              true,
	"quotes/settled.go":              true,
	"regimecore/helpers.go":          true,
	"regimecore/history_cache.go":    true,
	"regimecore/metadata.go":         true,
	"regimecore/series_cache.go":     true,
	"regimecore/snapshot_cache.go":   true,
	"regimecore/sources.go":          true,
	"regimecore/streaks.go":          true,
	"regimecore/testseams.go":        true,
	"regimequality/gamma.go":         true,
	"rulefacts/names.go":             true,
}

func runWallClock(pass *analysis.Pass) (any, error) {
	relPkg, inMod := relModulePath(pass.Pkg.Path())
	if !inMod {
		return nil, nil
	}
	isPure := pureCorePackages[relPkg]
	partName, isDaemonPart := strings.CutPrefix(relPkg, "internal/daemon/")
	if !isPure && !isDaemonPart {
		return nil, nil
	}

	for _, file := range pass.Files {
		filename, ok := isNonTestProdFile(pass, file)
		if !ok {
			continue
		}
		base := filepath.Base(filename)
		if isDaemonPart && legacyDaemonPartClockFiles[partName+"/"+base] {
			continue // exact count enforced by tools/daemonshape [clock] ratchet
		}
		relFile := relPkg + "/" + base
		capCount := 0
		if isPure {
			capCount = legacyPureCoreClockCaps[relFile]
		}
		var hits []*ast.Ident
		ast.Inspect(file, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			fn, ok := pass.TypesInfo.Uses[id].(*types.Func)
			if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "time" || !bannedTimeFuncs[fn.Name()] {
				return true
			}
			hits = append(hits, id)
			return true
		})
		if len(hits) > capCount {
			for _, id := range hits[capCount:] {
				fn := pass.TypesInfo.Uses[id].(*types.Func)
				pass.Reportf(id.Pos(), "ambient wall-clock read time.%s in %s; pass an explicit observed timestamp or injected clock func() time.Time", fn.Name(), relPkg)
			}
		}
	}
	return nil, nil
}
