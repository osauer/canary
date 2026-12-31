// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	_ "embed"
	"go/ast"
	"go/token"
	"strconv"
	"strings"

	"github.com/osauer/vetrules"
	"golang.org/x/tools/go/analysis"
)

//go:embed non_race_packages.txt
var nonRacePackagesRaw string

var nonRacePackages = parseNonRacePackages(nonRacePackagesRaw)

func parseNonRacePackages(raw string) map[string]bool {
	out := map[string]bool{}
	for line := range strings.SplitSeq(raw, "\n") {
		line, _, _ = strings.Cut(line, "#")
		if p := strings.TrimSpace(line); p != "" {
			out[p] = true
		}
	}
	return out
}

// RaceCoverageAnalyzer guarantees that every package tested without -race
// (listed in non_race_packages.txt) contains zero concurrency primitives in
// production code. The moment a package introduces a goroutine, channel,
// sync primitive, or atomic operation, vet fails until the package is moved
// into the -race tier.
var RaceCoverageAnalyzer = &analysis.Analyzer{
	Name: "racecoverage",
	Doc:  "reject concurrency primitives in packages listed in non_race_packages.txt",
	Run:  runRaceCoverage,
}

func runRaceCoverage(pass *analysis.Pass) (any, error) {
	relPkg, ok := canaryConfig.Rel(pass.Pkg.Path())
	if !ok || !nonRacePackages[relPkg] {
		return nil, nil
	}
	for _, file := range vetrules.ProdFiles(pass) {
		for _, imp := range file.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			if path == "sync" || path == "sync/atomic" {
				pass.Reportf(imp.Pos(), "package %s is tested without -race (tools/canaryvet/non_race_packages.txt) but imports %q; remove it from non_race_packages.txt so CI runs it under -race", relPkg, path)
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.GoStmt:
				pass.Reportf(x.Pos(), "package %s is tested without -race (tools/canaryvet/non_race_packages.txt) but starts a goroutine; remove it from non_race_packages.txt so CI runs it under -race", relPkg)
			case *ast.ChanType:
				pass.Reportf(x.Pos(), "package %s is tested without -race (tools/canaryvet/non_race_packages.txt) but uses channels; remove it from non_race_packages.txt so CI runs it under -race", relPkg)
			case *ast.SendStmt:
				pass.Reportf(x.Pos(), "package %s is tested without -race (tools/canaryvet/non_race_packages.txt) but sends on a channel; remove it from non_race_packages.txt so CI runs it under -race", relPkg)
			case *ast.UnaryExpr:
				if x.Op == token.ARROW {
					pass.Reportf(x.Pos(), "package %s is tested without -race (tools/canaryvet/non_race_packages.txt) but receives from a channel; remove it from non_race_packages.txt so CI runs it under -race", relPkg)
				}
			}
			return true
		})
	}
	return nil, nil
}
