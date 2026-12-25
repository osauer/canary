// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// JunkDrawerAnalyzer prevents generic dumping-ground packages and filenames
// (util, utils, helper, helpers, common, misc) where unrelated code accumulates.
var JunkDrawerAnalyzer = &analysis.Analyzer{
	Name: "junkdrawer",
	Doc:  "forbid generic dumping-ground package and file names (util, utils, helper, helpers, common, misc)",
	Run:  runJunkDrawer,
}

var bannedGenericNames = map[string]bool{
	"util":    true,
	"utils":   true,
	"helper":  true,
	"helpers": true,
	"common":  true,
	"misc":    true,
}

// legacyJunkFiles are the two pre-existing files from before the rule; both are
// also tracked in shape-debt.txt so once removed they cannot return.
var legacyJunkFiles = map[string]bool{
	"internal/daemon/helpers.go":            true,
	"internal/daemon/regimecore/helpers.go": true,
}

func runJunkDrawer(pass *analysis.Pass) (any, error) {
	relPkg, inMod := relModulePath(pass.Pkg.Path())
	if !inMod || strings.HasPrefix(relPkg, "pkg/futu/internal/pb/") {
		return nil, nil
	}
	if bannedGenericNames[pass.Pkg.Name()] && len(pass.Files) > 0 {
		pass.Reportf(pass.Files[0].Name.Pos(), "generic dumping-ground package name %q; name the package after the single concept it owns", pass.Pkg.Name())
	}
	for _, file := range pass.Files {
		filename, ok := isNonTestProdFile(pass, file)
		if !ok {
			continue
		}
		base := filepath.Base(filename)
		stem := strings.TrimSuffix(base, ".go")
		if !bannedGenericNames[stem] {
			continue
		}
		relFile := relPkg + "/" + base
		if relPkg == "" {
			relFile = base
		}
		if legacyJunkFiles[relFile] {
			continue
		}
		pass.Reportf(file.Name.Pos(), "generic dumping-ground filename %q; name the file after the domain responsibility it holds", base)
	}
	return nil, nil
}
