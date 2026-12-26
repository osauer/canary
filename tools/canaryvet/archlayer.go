// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

const (
	canaryModule = "github.com/osauer/canary/v5"
	testModule   = "canary.test"
)

// ArchLayerAnalyzer enforces the repository-wide package ownership and purity
// boundaries in docs/docs/internals/architecture.md, verdict evaluation
// authority, and typed RPC client dispatch.
var ArchLayerAnalyzer = &analysis.Analyzer{
	Name: "archlayer",
	Doc:  "enforce repository-wide architecture layer imports, pure-core I/O purity, verdict evaluation authority, and typed RPC client calls",
	Run:  runArchLayer,
}

// pureCorePackages are deterministic domain evaluators and shared contracts:
// they perform no OS, network, database, subprocess, or broker I/O.
var pureCorePackages = map[string]bool{
	"internal/core":          true,
	"internal/earningsdates": true,
	"internal/edge":          true,
	"internal/financing":     true,
	"internal/mandate":       true,
	"internal/regime":        true,
	"internal/regimerows":    true,
	"internal/register":      true,
	"internal/risk":          true,
	"internal/rpc":           true,
	"internal/rpc/api":       true,
	"internal/scorecard":     true,
	"internal/setups":        true,
	"internal/strategy":      true,
	"internal/stress":        true,
	"internal/wording":       true,
	"pkg/canaryrpc":          true,
}

// pureCoreForbiddenStdImports are standard-library and x/sys packages that
// perform ambient I/O, networking, filesystem access, or process control.
var pureCoreForbiddenStdImports = map[string]bool{
	"database/sql":        true,
	"database/sql/driver": true,
	"net":                 true,
	"net/http":            true,
	"net/rpc":             true,
	"os":                  true,
	"os/exec":             true,
	"os/signal":           true,
	"os/user":             true,
	"path/filepath":       true,
	"plugin":              true,
	"syscall":             true,
}

// inputPackages parse or fetch raw external feeds/statements without deciding
// trading or risk policy (docs/docs/internals/architecture.md).
var inputPackages = map[string]bool{
	"internal/breadth/spx": true,
	"internal/chainrec":    true,
	"internal/flexstmt":    true,
	"internal/ibkrledger":  true,
	"internal/macrosource": true,
	"internal/marketcal":   true,
}

// supportPackages are low-level utilities that hold no broker, risk, or daemon state.
var supportPackages = map[string]bool{
	"internal/config":          true,
	"internal/dial":            true,
	"internal/discover":        true,
	"internal/update":          true,
	"internal/procinfo":        true,
	"internal/feedback":        true,
	"internal/redact":          true,
	"internal/publichttp":      true,
	"internal/loglevel":        true,
	"internal/logrotate":       true,
	"internal/logepisode":      true,
	"internal/xdgcache":        true,
	"internal/productidentity": true,
}

// daemonOnlyEvaluators are pure-core verdict functions that only the daemon
// (plus the defining pure-core packages themselves) may call. Readers fetch
// the daemon's computed snapshot over RPC instead of re-evaluating verdicts.
var daemonOnlyEvaluators = map[string]map[string]bool{
	"internal/stress":    {"Compose": true, "ComputeStress": true},
	"internal/regime":    {"BuildClusterBands": true, "BuildPosture": true, "BuildLifecycle": true, "BuildSourceHealth": true, "Headline": true},
	"internal/rpc":       {"CompactPositionsRisk": true},
	"internal/scorecard": {"Evaluate": true, "BuildLedger": true, "PosteriorAbove": true, "EValue": true, "ImpliedVol": true},
	"internal/edge":      {"PositionChanges": true},
	"internal/mandate":   {"Evaluate": true, "EvaluateCapital": true, "WithLeg": true},
	"internal/core":      {"Measure": true, "MeasureWith": true, "SizeTarget": true, "Guard": true, "GuardWith": true, "Headroom": true, "Decide": true, "DigestFor": true, "Replay": true},
	"internal/register":  {"Resolve": true},
}

var brokerWriteMethodRE = regexp.MustCompile(`^(Submit(Paper)?Order|Cancel(Paper)?Order|StageOrder|PlaceOrder|PreviewOrderWhatIf)`)

var rpcSenderMethods = map[string]bool{
	"Call":           true,
	"call":           true,
	"callPrivate":    true,
	"callCashPolicy": true,
	"callTimed":      true,
}

func relModulePath(pkgPath string) (string, bool) {
	for _, mod := range []string{canaryModule, testModule} {
		if pkgPath == mod {
			return "", true
		}
		if rest, ok := strings.CutPrefix(pkgPath, mod+"/"); ok {
			return rest, true
		}
	}
	return "", false
}

func isNonTestProdFile(pass *analysis.Pass, f *ast.File) (string, bool) {
	filename := pass.Fset.Position(f.Pos()).Filename
	base := filepath.Base(filename)
	if strings.HasSuffix(base, "_test.go") {
		return "", false
	}
	norm := filepath.ToSlash(filename)
	if strings.Contains(norm, "/pkg/futu/internal/pb/") {
		return "", false
	}
	return filename, true
}

func runArchLayer(pass *analysis.Pass) (any, error) {
	relPkg, inMod := relModulePath(pass.Pkg.Path())
	if !inMod || strings.HasPrefix(relPkg, "pkg/futu/internal/pb/") {
		return nil, nil
	}

	unclassifiedInternal := hasPkgPrefix(relPkg, "internal") && !isClassifiedInternalPackage(relPkg)

	for _, file := range pass.Files {
		if _, ok := isNonTestProdFile(pass, file); !ok {
			continue
		}
		if unclassifiedInternal {
			pass.Reportf(file.Name.Pos(), "unclassified internal package %q; declare its layer in tools/canaryvet/archlayer.go (architecture.md)", relPkg)
			unclassifiedInternal = false
		}
		checkFileImports(pass, relPkg, file)
		checkVerdictAuthority(pass, relPkg, file)
		checkBrokerSeamWrites(pass, relPkg, file)
		checkTypedRPCSends(pass, relPkg, file)
	}
	return nil, nil
}

func isClassifiedInternalPackage(relPkg string) bool {
	return pureCorePackages[relPkg] ||
		inputPackages[relPkg] ||
		supportPackages[relPkg] ||
		isAdapterPackage(relPkg) ||
		hasPkgPrefix(relPkg, "internal/broker") ||
		hasPkgPrefix(relPkg, "internal/daemon") ||
		hasPkgPrefix(relPkg, "internal/cmd")
}

func checkFileImports(pass *analysis.Pass, relPkg string, file *ast.File) {
	for _, imp := range file.Imports {
		impPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		relImp, impInMod := relModulePath(impPath)

		switch {
		case pureCorePackages[relPkg]:
			if pureCoreForbiddenStdImports[impPath] || strings.HasPrefix(impPath, "golang.org/x/sys/") {
				pass.Reportf(imp.Pos(), "pure package %s must not import I/O or OS package %q (architecture.md)", relPkg, impPath)
				continue
			}
			if impInMod && (hasPkgPrefix(relImp, "internal/daemon") ||
				hasPkgPrefix(relImp, "internal/broker") ||
				hasPkgPrefix(relImp, "pkg/ibkr") ||
				hasPkgPrefix(relImp, "pkg/futu") ||
				hasPkgPrefix(relImp, "internal/cli") ||
				hasPkgPrefix(relImp, "internal/mcp") ||
				hasPkgPrefix(relImp, "internal/app") ||
				relImp == "internal/dial") {
				pass.Reportf(imp.Pos(), "pure package %s must not import runtime, broker, or adapter package %q (architecture.md)", relPkg, relImp)
			}

		case relPkg == "internal/broker":
			if pureCoreForbiddenStdImports[impPath] {
				pass.Reportf(imp.Pos(), "broker read seam %s must stay transport-neutral and not import %q", relPkg, impPath)
				continue
			}
			if impInMod && (hasPkgPrefix(relImp, "internal/rpc") ||
				hasPkgPrefix(relImp, "internal/daemon") ||
				hasPkgPrefix(relImp, "pkg/ibkr") ||
				hasPkgPrefix(relImp, "pkg/futu")) {
				pass.Reportf(imp.Pos(), "broker read seam %s must not import %q (architecture.md)", relPkg, relImp)
			}

		case hasPkgPrefix(relPkg, "internal/broker/"):
			if impInMod && (hasPkgPrefix(relImp, "internal/rpc") || hasPkgPrefix(relImp, "internal/daemon")) {
				pass.Reportf(imp.Pos(), "broker adapter %s must not import %q (architecture.md)", relPkg, relImp)
			}

		case relPkg == "pkg/ibkr" || relPkg == "pkg/futu":
			if impInMod && (hasPkgPrefix(relImp, "internal/risk") ||
				hasPkgPrefix(relImp, "internal/rpc") ||
				hasPkgPrefix(relImp, "internal/daemon") ||
				hasPkgPrefix(relImp, "internal/cli") ||
				hasPkgPrefix(relImp, "internal/mcp") ||
				hasPkgPrefix(relImp, "internal/app")) {
				pass.Reportf(imp.Pos(), "wire client %s must not import policy, RPC, daemon, or adapter package %q (architecture.md)", relPkg, relImp)
			}

		case isAdapterPackage(relPkg):
			if impPath == "database/sql" {
				pass.Reportf(imp.Pos(), "adapter %s must not open SQL databases directly; state belongs to the daemon", relPkg)
				continue
			}
			if !impInMod {
				continue
			}
			if relPkg == "internal/cli" && (relImp == "internal/daemon/policyfiles" ||
				(relImp == "internal/daemon" && isLegacyCLIPolicyFile(pass, file))) {
				continue // CLI `canary policy` materialises default templates offline
			}
			if hasPkgPrefix(relImp, "internal/daemon") ||
				hasPkgPrefix(relImp, "internal/broker") ||
				hasPkgPrefix(relImp, "pkg/ibkr") ||
				hasPkgPrefix(relImp, "pkg/futu") {
				pass.Reportf(imp.Pos(), "adapter %s must communicate through RPC contracts, never import %q directly (architecture.md)", relPkg, relImp)
			}

		case inputPackages[relPkg]:
			if impInMod && relPkg == "internal/breadth/spx" && relImp == "internal/daemon/corestore" {
				continue // recorded in shape-debt.txt [edge]
			}
			if impInMod && (hasPkgPrefix(relImp, "internal/risk") ||
				hasPkgPrefix(relImp, "internal/daemon") ||
				hasPkgPrefix(relImp, "internal/broker") ||
				hasPkgPrefix(relImp, "pkg/ibkr") ||
				hasPkgPrefix(relImp, "pkg/futu") ||
				hasPkgPrefix(relImp, "internal/cli") ||
				hasPkgPrefix(relImp, "internal/mcp") ||
				hasPkgPrefix(relImp, "internal/app")) {
				pass.Reportf(imp.Pos(), "input package %s must not decide policy or import %q (architecture.md)", relPkg, relImp)
			}

		case supportPackages[relPkg]:
			if impInMod && (hasPkgPrefix(relImp, "internal/daemon") ||
				hasPkgPrefix(relImp, "internal/broker") ||
				hasPkgPrefix(relImp, "pkg/ibkr") ||
				hasPkgPrefix(relImp, "pkg/futu") ||
				hasPkgPrefix(relImp, "internal/risk")) {
				pass.Reportf(imp.Pos(), "support package %s must not import broker, risk, or daemon package %q (architecture.md)", relPkg, relImp)
			}
		}
	}
}

func isAdapterPackage(relPkg string) bool {
	return relPkg == "internal/cli" ||
		relPkg == "internal/mcp" ||
		hasPkgPrefix(relPkg, "internal/app") ||
		relPkg == "internal/reportingsetup" ||
		relPkg == "internal/agentconfig" ||
		relPkg == "internal/agentguard" ||
		relPkg == "pkg/canary"
}

func isLegacyCLIPolicyFile(pass *analysis.Pass, file *ast.File) bool {
	switch filepath.Base(pass.Fset.Position(file.Pos()).Filename) {
	case "policy_check.go", "policy_default.go", "policy_effective.go", "policy_ensure.go", "rules_policy.go":
		return true
	}
	return false
}

func hasPkgPrefix(pkg, prefix string) bool {
	prefix = strings.TrimSuffix(prefix, "/")
	return pkg == prefix || strings.HasPrefix(pkg, prefix+"/")
}

func checkVerdictAuthority(pass *analysis.Pass, relPkg string, file *ast.File) {
	if hasPkgPrefix(relPkg, "internal/daemon") || pureCorePackages[relPkg] || hasPkgPrefix(relPkg, "regimelab") {
		return
	}
	ast.Inspect(file, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		fn, ok := pass.TypesInfo.Uses[id].(*types.Func)
		if !ok || fn.Pkg() == nil {
			return true
		}
		targetPkg, inMod := relModulePath(fn.Pkg().Path())
		if !inMod {
			return true
		}
		if daemonOnlyEvaluators[targetPkg][fn.Name()] {
			pass.Reportf(id.Pos(), "%s calls %s.%s; readers must fetch the daemon's computed verdict over RPC instead of evaluating locally", relPkg, filepath.Base(targetPkg), fn.Name())
		}
		return true
	})
}

func checkBrokerSeamWrites(pass *analysis.Pass, relPkg string, file *ast.File) {
	if !hasPkgPrefix(relPkg, "internal/broker") && relPkg != "pkg/futu" {
		return
	}
	if relPkg == "pkg/futu" {
		for _, decl := range file.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && brokerWriteMethodRE.MatchString(fd.Name.Name) {
				pass.Reportf(fd.Name.Pos(), "pkg/futu is read-only and must not declare broker write method %s", fd.Name.Name)
			}
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		fn, ok := pass.TypesInfo.Uses[id].(*types.Func)
		if !ok || fn.Type().(*types.Signature).Recv() == nil {
			return true
		}
		if brokerWriteMethodRE.MatchString(fn.Name()) {
			pass.Reportf(id.Pos(), "%s is a read-only surface and must not reference broker write method %s", relPkg, fn.Name())
		}
		return true
	})
}

func checkTypedRPCSends(pass *analysis.Pass, relPkg string, file *ast.File) {
	if hasPkgPrefix(relPkg, "internal/daemon") ||
		hasPkgPrefix(relPkg, "internal/rpc") ||
		hasPkgPrefix(relPkg, "internal/dial") ||
		hasPkgPrefix(relPkg, "pkg/canarytest") {
		return
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		isSender := funcTakesMethodString(fn)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) < 3 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || !rpcSenderMethods[sel.Sel.Name] {
				return true
			}
			if fnObj, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func); ok && fnObj.Pkg() != nil && fnObj.Type().(*types.Signature).Recv() == nil {
				if targetPkg, inMod := relModulePath(fnObj.Pkg().Path()); inMod && targetPkg == "internal/rpc" && fnObj.Name() == "Call" {
					return true
				}
			}
			switch arg := call.Args[1].(type) {
			case *ast.SelectorExpr:
				if x, ok := arg.X.(*ast.Ident); ok && x.Name == "rpc" && strings.HasPrefix(arg.Sel.Name, "Method") {
					pass.Reportf(call.Pos(), "sends rpc.%s directly; use rpc.Call with api.%s so request/result types are checked", arg.Sel.Name, strings.TrimPrefix(arg.Sel.Name, "Method"))
				}
			case *ast.BasicLit:
				if arg.Kind == token.STRING {
					pass.Reportf(call.Pos(), "sends RPC method %s by raw string; use rpc.Call with its api declaration", arg.Value)
				}
			case *ast.Ident:
				if !isSender {
					pass.Reportf(call.Pos(), "sends RPC method chosen dynamically in %s; use rpc.Call with its api declaration", arg.Name)
				}
			}
			return true
		})
	}
}

func funcTakesMethodString(fn *ast.FuncDecl) bool {
	if fn.Type.Params == nil {
		return false
	}
	for _, field := range fn.Type.Params.List {
		if id, ok := field.Type.(*ast.Ident); ok && id.Name == "string" {
			if slices.ContainsFunc(field.Names, func(n *ast.Ident) bool { return n.Name == "method" }) {
				return true
			}
		}
	}
	return false
}
