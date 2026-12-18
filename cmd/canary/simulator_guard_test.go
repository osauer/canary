// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// simulatorSetters are the calls that install a simulated exchange session
// or move the simulated clock (internal/marketcal/simulated.go). The daemon
// reads the simulated calendar and clock, so the installed binary links the
// readers; as long as nothing it links calls a setter, they read the
// official calendar and the wall clock.
var simulatorSetters = []string{"SimulateSession", "SimulateSessions", "SimulateSessionPhase", "AdvanceSimulatedClock"}

// The installed binary never runs a simulated daemon. Over every package
// `go build ./cmd/canary` links, in both build modes, it links no simulator
// package (pkg/ibkr/twssim, cmd/canary-sim), sets no field named Simulator
// (daemon.Options.Simulator), and calls no simulator setter. The packages
// come from the go command, not git, and every non-test file of each is
// parsed, including the files only another platform builds, so a call
// from any linked package counts, not only cmd/canary's own files. It
// replaces a text scan of cmd/canary/*.go and a git grep that skipped
// without git (2026-12-18). A build tag on the setters would not hold:
// store-compat-check, the demo test and `go run ./cmd/canary-sim` all
// build the simulator without one.
func TestInstalledBinaryNeverSimulates(t *testing.T) {
	for _, tags := range []string{"", "trading"} {
		pkgs := linkedPackages(t, tags)
		if len(pkgs) < 20 {
			t.Fatalf("-tags=%q: only %d module packages linked; the listing is wrong", tags, len(pkgs))
		}
		for _, p := range pkgs {
			if strings.HasSuffix(p.ImportPath, "/pkg/ibkr/twssim") || strings.Contains(p.ImportPath, "/twssim/") || strings.HasSuffix(p.ImportPath, "/cmd/canary-sim") {
				t.Errorf("-tags=%q: the installed binary links the simulator package %s", tags, p.ImportPath)
			}
			for _, name := range slices.Concat(p.GoFiles, p.CgoFiles, p.IgnoredGoFiles) {
				if strings.HasSuffix(name, "_test.go") {
					continue
				}
				for _, finding := range simulatorUses(t, filepath.Join(p.Dir, name)) {
					t.Errorf("-tags=%q: %s", tags, finding)
				}
			}
		}
	}
}

type linkedPackage struct {
	ImportPath string
	Dir        string
	Module     *struct{ Main bool }
	GoFiles    []string
	CgoFiles   []string
	// IgnoredGoFiles are the package's files this build leaves out: those
	// of another platform or build mode.
	IgnoredGoFiles []string
}

// linkedPackages are this module's packages that cmd/canary links with tags.
func linkedPackages(t *testing.T, tags string) []linkedPackage {
	t.Helper()
	cmd := exec.Command("go", "list", "-deps", "-json=ImportPath,Dir,Module,GoFiles,CgoFiles,IgnoredGoFiles", "-tags="+tags, ".")
	out, err := cmd.Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			t.Fatalf("go list: %v\n%s", err, exit.Stderr)
		}
		t.Fatalf("go list: %v", err)
	}
	var pkgs []linkedPackage
	for dec := json.NewDecoder(strings.NewReader(string(out))); ; {
		var p linkedPackage
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if p.Module != nil && p.Module.Main {
			pkgs = append(pkgs, p)
		}
	}
	return pkgs
}

// simulatorUses names each place in file that sets a Simulator field or
// calls a simulator setter. The setters' own declarations are skipped; a
// call inside them is the setter itself.
func simulatorUses(t *testing.T, file string) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	at := func(n ast.Node, what string) { out = append(out, fset.Position(n.Pos()).String()+": "+what) }
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			if n.Recv == nil && slices.Contains(simulatorSetters, n.Name.Name) {
				return false
			}
		case *ast.KeyValueExpr:
			if key, ok := n.Key.(*ast.Ident); ok && key.Name == "Simulator" {
				at(n, "sets a Simulator field")
			}
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "Simulator" {
					at(n, "sets a Simulator field")
				}
			}
		case *ast.Ident:
			if slices.Contains(simulatorSetters, n.Name) {
				at(n, "names the simulator setter "+n.Name)
			}
		}
		return true
	})
	return out
}
