// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

var (
	deadcodeTargetRE = regexp.MustCompile(`^(?:internal|cmd)/|^pkg/ibkr/[^/]+ (?:[^ ]*\.)?[a-z][A-Za-z0-9_]*$`)
	tradingSkipRE    = regexp.MustCompile(`(?i)go:build[ \t]+.*trading|tradingBuild|tradingEnabled|TradingStatus|CanWrite|brokerWrite|OrderPlace|OrderModify|OrderCancel|OrderExercise|ProposalSubmit|OpportunitySubmit|MandateCutStep|ProtectiveOCA|ProtectiveStopGuard|StockEntryStop|MethodOrder|MethodTradeProposals|MethodReduce|MethodBundle|MethodOpportunities|handleOrderPlace|handleOrderModify|handleOrderCancel|handleExercise|placeOrder|modifyOrder|cancelOrder|proposalPlaceOrder|proposalCancelOrder|proposalSubmit|submitOptionExercise|stepMandateCut|protectiveStopGuard|protectiveOCA|withdrawUnprotected|pre_authorised|preAuthorised|dispatchRaw|\.Start\(|newOrderPreviewTestServer|trading_disabled|order_place_trading|mandate_cut_step|protective_oca|protective_stop_guard|stock_entry_stop|proposal_submit|opportunity_submit`)
	goTestFuncLineRE = regexp.MustCompile(`^func (Test[A-Za-z0-9_]+)\(`)
)

// cmdDeadcode verifies that no unreachable function sits outside _test.go across
// the four shipped OS/tag combinations, except what reachedOtherwise finds in use and exact
// entries in scripts/deadcode-allow.txt.
func cmdDeadcode(args []string, stdout io.Writer) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("usage: release-check deadcode")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	toolOut, err := execCmdEnv(root, []string{"GOWORK=off"}, "go", "-C", "tools", "tool", "-n", "deadcode")
	if err != nil {
		return 1, err
	}
	tool := strings.TrimSpace(toolOut)

	type variant struct {
		goos string
		tags string
	}
	variants := []variant{
		{"darwin", ""},
		{"darwin", "trading"},
		{"linux", ""},
		{"linux", "trading"},
	}
	results := make([]map[string]bool, len(variants))
	errs := make([]error, len(variants))
	var wg sync.WaitGroup
	for i, v := range variants {
		wg.Go(func() {
			pkgOut, err := execCmdEnv(root, []string{"GOOS=" + v.goos}, "./scripts/go-tracked-packages.sh", "-tags", v.tags, "./...")
			if err != nil {
				errs[i] = err
				return
			}
			pkgs := strings.Fields(pkgOut)
			dcArgs := []string{"-tags", v.tags, "-f", "{{range .Funcs}}{{println .Position.File .Name}}{{end}}"}
			dcArgs = append(dcArgs, pkgs...)
			rawOut, err := execCmdEnv(root, []string{"GOOS=" + v.goos, "CGO_ENABLED=0"}, tool, dcArgs...)
			if err != nil {
				errs[i] = err
				return
			}
			set := map[string]bool{}
			for line := range strings.SplitSeq(rawOut, "\n") {
				line = strings.TrimSpace(line)
				if line != "" && deadcodeTargetRE.MatchString(line) {
					set[line] = true
				}
			}
			results[i] = set
		})
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			return 1, e
		}
	}

	dead := map[string]bool{}
	for k := range results[0] {
		inAll := true
		for j := 1; j < len(results); j++ {
			if !results[j][k] {
				inAll = false
				break
			}
		}
		if inAll {
			dead[k] = true
		}
	}

	lsOut, err := execCmd(root, "git", "ls-files", "--cached", "--others", "--exclude-standard", "*.go")
	if err != nil {
		return 1, err
	}
	module, err := execCmd(root, "go", "list", "-m")
	if err != nil {
		return 1, err
	}
	used, err := reachedOtherwise(root, strings.TrimSpace(module), nonEmptyLines(lsOut), dead)
	if err != nil {
		return 1, err
	}
	for k := range used {
		delete(dead, k)
	}

	allowRaw, err := os.ReadFile(filepath.Join(root, "scripts/deadcode-allow.txt"))
	if err != nil {
		return 1, err
	}
	allowed := parseDeadcodeAllowlist(string(allowRaw))

	var added, stale []string
	for k := range dead {
		if !allowed[k] {
			added = append(added, k)
		}
	}
	for k := range allowed {
		if !dead[k] {
			stale = append(stale, k)
		}
	}
	slices.Sort(added)
	slices.Sort(stale)

	var msg []string
	if len(added) > 0 {
		msg = append(msg, "no shipped command reaches these functions:\n  "+strings.Join(added, "\n  ")+"\ndelete them, or move what only tests call into a _test.go file")
	}
	if len(stale) > 0 {
		msg = append(msg, "these lines of scripts/deadcode-allow.txt no longer apply; remove them:\n  "+strings.Join(stale, "\n  "))
	}
	if len(msg) > 0 {
		return 1, errors.New(strings.Join(msg, "\n"))
	}
	fmt.Fprintf(stdout, "deadcode-check: OK (%d in use by reflection, client programs or other packages' tests; %d listed exceptions)\n", len(used), len(allowed))
	return 0, nil
}

func parseDeadcodeAllowlist(raw string) map[string]bool {
	out := map[string]bool{}
	for line := range strings.SplitSeq(raw, "\n") {
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line != "" {
			out[line] = true
		}
	}
	return out
}

// cmdConsumerBuild verifies that an external Go module importing Canary's 8 public
// packages compiles offline against a `git archive` export of CONSUMER_REF (default HEAD).
func cmdConsumerBuild(args []string, stdout io.Writer) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("usage: release-check consumer-build")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	ref := os.Getenv("CONSUMER_REF")
	if ref == "" {
		ref = "HEAD"
	}
	module := os.Getenv("CONSUMER_MODULE")
	if module == "" {
		module = "github.com/osauer/canary/v5"
	}
	pkgsEnv := os.Getenv("CONSUMER_PACKAGES")
	if pkgsEnv == "" {
		pkgsEnv = "pkg/canary pkg/canarytest pkg/canarytest/policyfile pkg/canaryrpc pkg/futu pkg/futu/futusim pkg/ibkr pkg/ibkr/twssim"
	}
	packages := strings.Fields(pkgsEnv)

	commitOut, err := execCmd(root, "git", "rev-parse", "--short", ref+"^{commit}")
	if err != nil {
		return 1, err
	}
	commit := strings.TrimSpace(commitOut)

	work, err := os.MkdirTemp("", "canary-consumer-build-*")
	if err != nil {
		return 1, err
	}
	defer func() {
		_ = filepath.WalkDir(work, func(p string, _ fs.DirEntry, _ error) error {
			_ = os.Chmod(p, 0o700)
			return nil
		})
		_ = os.RemoveAll(work)
	}()

	srcDir := filepath.Join(work, "src")
	consumerDir := filepath.Join(work, "consumer")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		return 1, err
	}
	if err := os.MkdirAll(consumerDir, 0o755); err != nil {
		return 1, err
	}
	tarPath := filepath.Join(work, "src.tar")
	if _, err := execCmd(root, "git", "archive", "--format=tar", "-o", tarPath, ref); err != nil {
		return 1, err
	}
	if _, err := execCmd(work, "tar", "-xf", tarPath, "-C", srcDir); err != nil {
		return 1, err
	}

	declared, err := parseModulePath(filepath.Join(srcDir, "go.mod"))
	if err != nil {
		return 1, err
	}
	if declared != module {
		return 1, fmt.Errorf("commit %s declares module %s, consumer requires %s", commit, declared, module)
	}

	var importLines []string
	for _, pkg := range packages {
		dir := filepath.Join(srcDir, filepath.FromSlash(pkg))
		impPath := module + "/" + pkg
		if pkg == "." {
			dir = srcDir
			impPath = module
		}
		entries, err := os.ReadDir(dir)
		found := false
		if err == nil {
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go") {
					found = true
					break
				}
			}
		}
		if !found {
			return 1, fmt.Errorf("commit %s has no non-test Go package at %s", commit, pkg)
		}
		importLines = append(importLines, fmt.Sprintf("\t_ %q", impPath))
	}

	goVer := "1.27.5"
	if gomodRaw, err := os.ReadFile(filepath.Join(srcDir, "go.mod")); err == nil {
		for line := range strings.SplitSeq(string(gomodRaw), "\n") {
			f := strings.Fields(line)
			if len(f) == 2 && f[0] == "go" {
				goVer = f[1]
				break
			}
		}
	}
	version := "v0.0.0"
	if idx := strings.LastIndexByte(module, '/'); idx >= 0 {
		if tail := module[idx+1:]; strings.HasPrefix(tail, "v") {
			version = tail + ".0.0"
		}
	}
	consumerMod := fmt.Sprintf("module example.test/consumer\n\ngo %s\n\nrequire %s %s\n\nreplace %s => ../src\n", goVer, module, version, module)
	if err := os.WriteFile(filepath.Join(consumerDir, "go.mod"), []byte(consumerMod), 0o644); err != nil {
		return 1, err
	}
	if sumBytes, err := os.ReadFile(filepath.Join(srcDir, "go.sum")); err == nil {
		if err := os.WriteFile(filepath.Join(consumerDir, "go.sum"), sumBytes, 0o644); err != nil {
			return 1, err
		}
	}
	mainSrc := fmt.Sprintf("package main\n\nimport (\n%s\n)\n\nfunc main() {}\n", strings.Join(importLines, "\n"))
	if err := os.WriteFile(filepath.Join(consumerDir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		return 1, err
	}
	if _, err := execCmdEnv(consumerDir, []string{"GOWORK=off", "GOPROXY=off", "GOFLAGS=-mod=mod"}, "go", "build", "-o", os.DevNull, "."); err != nil {
		return 1, fmt.Errorf("consumer of %s at %s failed to build: %w", module, commit, err)
	}
	fmt.Fprintf(stdout, "consumer build: a consumer importing %d packages of %s builds against %s\n", len(packages), module, commit)
	return 0, nil
}

// cmdTradingSkipList prints sorted top-level Test* names in dir (default internal/daemon)
// that are provably independent of -tags trading.
func cmdTradingSkipList(args []string, stdout io.Writer) (int, error) {
	dir := "internal/daemon"
	if len(args) == 1 {
		dir = args[0]
	} else if len(args) > 1 {
		return 2, errors.New("usage: release-check trading-skip-list [dir]")
	}
	names, err := collectTradingIndependentTests(dir)
	if err != nil {
		return 1, err
	}
	for _, n := range names {
		fmt.Fprintln(stdout, n)
	}
	return 0, nil
}

func collectTradingIndependentTests(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		text := string(raw)
		hasBuildTag := false
		for line := range strings.SplitSeq(text, "\n") {
			if strings.HasPrefix(line, "//go:build ") {
				hasBuildTag = true
				break
			}
		}
		if hasBuildTag || tradingSkipRE.MatchString(text) {
			continue
		}
		for line := range strings.SplitSeq(text, "\n") {
			if m := goTestFuncLineRE.FindStringSubmatch(line); m != nil && m[1] != "TestMain" {
				seen[m[1]] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	slices.Sort(out)
	return out, nil
}

// cmdPackagingSuite executes the 4 release-packaging test scripts in parallel and
// verifies build-mcpb.sh pins PRIVACY.md to the release tag.
func cmdPackagingSuite(args []string, stdout io.Writer) (int, error) {
	jobs := 4
	if len(args) == 1 {
		n, err := strconv.Atoi(args[0])
		if err != nil || n <= 0 {
			return 2, errors.New("packaging-suite jobs must be a positive integer")
		}
		jobs = n
	} else if len(args) > 1 {
		return 2, errors.New("usage: release-check packaging-suite [jobs]")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	tests := []string{
		"./scripts/build-release-target_test.sh",
		"./scripts/build-release-artifacts_test.sh",
		"./scripts/build-mcpb_test.sh",
		"./scripts/install_test.sh",
	}
	for start := 0; start < len(tests); start += jobs {
		end := min(start+jobs, len(tests))
		batch := tests[start:end]
		outs := make([]string, len(batch))
		errs := make([]error, len(batch))
		var wg sync.WaitGroup
		for i, script := range batch {
			wg.Go(func() {
				outs[i], errs[i] = execCmd(root, script)
			})
		}
		wg.Wait()
		failed := false
		for i, out := range outs {
			_, _ = io.WriteString(stdout, out)
			if errs[i] != nil {
				failed = true
			}
		}
		if failed {
			for i, e := range errs {
				if e != nil {
					return 1, fmt.Errorf("%s failed: %w", filepath.Base(batch[i]), e)
				}
			}
		}
	}
	mcpbRaw, err := os.ReadFile(filepath.Join(root, "scripts/build-mcpb.sh"))
	if err != nil {
		return 1, err
	}
	if !bytes.Contains(mcpbRaw, []byte("blob/$version/PRIVACY.md")) {
		return 1, errors.New("MCP bundle privacy policy in scripts/build-mcpb.sh is not pinned to release tag")
	}
	fmt.Fprintln(stdout, "check-release-packaging: OK")
	return 0, nil
}

// cmdFutuCoverage enforces the 80% statement coverage floor on pkg/futu.
func cmdFutuCoverage(args []string, stdout io.Writer) (int, error) {
	floor := 80
	if len(args) == 1 {
		n, err := strconv.Atoi(args[0])
		if err != nil || n <= 0 || n > 100 {
			return 2, errors.New("usage: release-check futu-coverage [floor-pct]")
		}
		floor = n
	} else if len(args) > 1 {
		return 2, errors.New("usage: release-check futu-coverage [floor-pct]")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	tmp, err := os.CreateTemp("", "pkg-futu-cover-*.out")
	if err != nil {
		return 1, err
	}
	profPath := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(profPath)

	if _, err := execCmd(root, "go", "test", "-coverpkg=./pkg/futu", "-coverprofile="+profPath, "./pkg/futu"); err != nil {
		return 1, err
	}
	fnOut, err := execCmd(root, "go", "tool", "cover", "-func="+profPath)
	if err != nil {
		return 1, err
	}
	pct, _, err := formatCoverageBadge("futu", fnOut)
	if err != nil {
		return 1, err
	}
	wholeStr, _, _ := strings.Cut(strings.TrimSuffix(pct, "%"), ".")
	n, _ := strconv.Atoi(wholeStr)
	if n < floor {
		return 1, fmt.Errorf("pkg/futu statement coverage %s is below the %d%% floor", pct, floor)
	}
	fmt.Fprintf(stdout, "test-pkg: pkg/futu statement coverage %s (floor %d%%)\n", pct, floor)
	return 0, nil
}

// cmdAppSyntax verifies embedded SPA JavaScript syntax (via node --check) and manifest JSON validity.
func cmdAppSyntax(args []string) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("usage: release-check app-syntax")
	}
	if _, err := exec.LookPath("node"); err != nil {
		return 1, errors.New("node not found — app-syntax-check is binding, install Node.js")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	webDir := filepath.Join(root, "internal/app/web")
	entries, err := os.ReadDir(webDir)
	if err != nil {
		return 1, err
	}
	jsCount := 0
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".js") {
			jsCount++
			if _, err := execCmd(root, "node", "--check", filepath.Join(webDir, e.Name())); err != nil {
				return 1, err
			}
		}
	}
	if jsCount == 0 {
		return 1, errors.New("no internal/app/web/*.js files found")
	}
	if _, err := readJSONObject(filepath.Join(webDir, "manifest.webmanifest")); err != nil {
		return 1, err
	}
	return 0, nil
}

// cmdGofmtCheck verifies all tracked and untracked-non-ignored Go files are gofmt'd and cleanly imported.
func cmdGofmtCheck(args []string, stdout io.Writer) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("usage: release-check gofmt-check")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	lsOut, err := execCmd(root, "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "*.go")
	if err != nil {
		return 1, err
	}
	var files []string
	for p := range strings.SplitSeq(lsOut, "\x00") {
		if p == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(p))); err == nil {
			files = append(files, p)
		}
	}
	if len(files) > 0 {
		out, err := execCmd(root, "gofmt", append([]string{"-l"}, files...)...)
		if err != nil {
			return 1, err
		}
		if strings.TrimSpace(out) != "" {
			return 1, fmt.Errorf("the following Go files need formatting (run 'make fmt'):\n%s", strings.TrimSpace(out))
		}
	}
	return cmdGoImports(nil, stdout)
}

// cmdModernizeCheck runs `go fix -diff` and `modernize` in parallel over tracked packages.
func cmdModernizeCheck(args []string) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("usage: release-check modernize-check")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	pkgOut, err := execCmd(root, "./scripts/go-tracked-packages.sh", "./...")
	if err != nil {
		return 1, err
	}
	pkgs := strings.Fields(pkgOut)
	var modPkgs []string
	for _, p := range pkgs {
		if !strings.HasPrefix(p, "./pkg/futu/internal/pb/") {
			modPkgs = append(modPkgs, p)
		}
	}
	toolOut, err := execCmdEnv(root, []string{"GOWORK=off"}, "go", "-C", "tools", "tool", "-n", "modernize")
	if err != nil {
		return 1, err
	}
	modTool := strings.TrimSpace(toolOut)

	var fixOut, modStderr string
	var fixErr, modErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		cmd := exec.Command("go", append([]string{"fix", "-diff"}, pkgs...)...)
		cmd.Dir = root
		b, err := cmd.CombinedOutput()
		fixOut = strings.TrimSpace(string(b))
		fixErr = err
	})
	wg.Go(func() {
		cmd := exec.Command(modTool, modPkgs...)
		cmd.Dir = root
		var errB bytes.Buffer
		cmd.Stderr = &errB
		modErr = cmd.Run()
		var kept []string
		for line := range strings.SplitSeq(errB.String(), "\n") {
			if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "go: downloading ") {
				kept = append(kept, line)
			}
		}
		modStderr = strings.Join(kept, "\n")
	})
	wg.Wait()

	if fixErr != nil {
		return 1, fmt.Errorf("go fix failed:\n%s", fixOut)
	}
	if fixOut != "" {
		return 1, fmt.Errorf("go fix found pending changes (apply with 'make modernize'):\n%s", fixOut)
	}
	if modErr != nil {
		return 1, fmt.Errorf("modernize failed or found pending changes (apply with 'make modernize'):\n%s", modStderr)
	}
	if modStderr != "" {
		return 1, fmt.Errorf("modernize found pending changes (apply with 'make modernize'):\n%s", modStderr)
	}
	return 0, nil
}

// --- plugin-listing ---

var (
	pluginNameStrictRE    = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`)
	pluginIconBadWordsRE  = regexp.MustCompile(`(?i)curl|wget|fetch|irm|iwr|iex|http|ftp|bash|zsh|\|[ \t]*sh`)
	pluginDownloadPipeRE  = regexp.MustCompile(`(?:curl|wget)[^|\n]*\|[ \t]*(?:sudo[ \t]+)?(?:ba|z)?sh`)
	pluginCredVarRE       = regexp.MustCompile(`(?i)[A-Za-z0-9_]*(?:token|secret|passw|credential|key)[A-Za-z0-9_]*`)
	pluginEnvDumpRE       = regexp.MustCompile(`^[^#]*(?:(?:^|[ \t|;&(])(?:printenv|env|set)[ \t]*(?:[|;)]|$)|\|[ \t]*(?:printenv|env|set)(?:[ \t]|$)|export[ \t]+-p)`)
	pluginRootRefRE       = regexp.MustCompile(`\$\{CLAUDE_PLUGIN_ROOT\}/([A-Za-z0-9._/-]*)`)
	pluginLauncherPkgRE   = regexp.MustCompile(`(?:^|[ \t/])(?:npx|bunx|pnpm|yarn|uvx|pipx|uv)(?:[ \t]|$)`)
	pluginPreToolBannedRE = regexp.MustCompile(`printf|2>&1|[Aa]llow|[Aa]pprove`)
	pluginClimbUpRE       = regexp.MustCompile(`(?:^|[^.])\.\./`)
	pluginTokenToIBKRRE   = regexp.MustCompile(`token.*goes only to IBKR`)
	yamlKeyLineRE         = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*:`)
	yamlBlockScalarRE     = regexp.MustCompile(`:[ \t]*[>|][-+]?[ \t]*$`)
)

// cmdPluginListing checks claude-plugin/ against Anthropic's plugin directory pre-submission rules.
func cmdPluginListing(args []string, stdout io.Writer) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("usage: release-check plugin-listing")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	if err := checkPluginListing(root); err != nil {
		return 1, err
	}
	fmt.Fprintln(stdout, "plugin-listing: claude-plugin/ meets the directory's checklist rules checked here")
	return 0, nil
}

func checkPluginListing(root string) error {
	bundle := filepath.Join(root, "claude-plugin")
	info, err := os.Stat(bundle)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("missing claude-plugin directory: %s", bundle)
	}
	var problems []string
	fail := func(format string, a ...any) {
		problems = append(problems, fmt.Sprintf(format, a...))
	}

	// Walk bundle for symlinks, OS junk files, file count, binary/size checks, and download-and-run lines.
	fileCount := 0
	var shellScripts []string
	var skillFiles []string
	_ = filepath.WalkDir(bundle, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			fail("walk %s: %v", p, walkErr)
			return nil
		}
		if p == bundle {
			return nil
		}
		rel, _ := filepath.Rel(bundle, p)
		rel = filepath.ToSlash(rel)
		base := filepath.Base(p)
		if base == ".DS_Store" || base == "Thumbs.db" || base == "desktop.ini" || base == "__MACOSX" {
			fail("system file claude-plugin/%s must not be in the plugin folder", rel)
		}
		if d.Type()&os.ModeSymlink != 0 {
			fail("symlink claude-plugin/%s is forbidden by the plugin directory", rel)
			return nil
		}
		if d.IsDir() {
			return nil
		}
		fileCount++
		raw, err := os.ReadFile(p)
		if err != nil {
			fail("read %s: %v", rel, err)
			return nil
		}
		ext := strings.ToLower(filepath.Ext(rel))
		switch ext {
		case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		default:
			if len(raw) >= 262144 {
				fail("%s is %d bytes (limit 256 KiB for non-image files)", rel, len(raw))
			}
			if bytes.IndexByte(raw, 0) >= 0 {
				fail("%s contains NUL bytes (binary non-image file)", rel)
			}
			if pluginDownloadPipeRE.Match(raw) {
				fail("download-and-run command in %s", rel)
			}
		}
		if ext == ".sh" {
			shellScripts = append(shellScripts, p)
		}
		if (ext == ".sh" || ext == ".json") && pluginClimbUpRE.Match(raw) {
			fail("path climbs out of the plugin folder in %s", rel)
		}
		if strings.HasPrefix(rel, "skills/") && base == "SKILL.md" {
			skillFiles = append(skillFiles, p)
		}
		return nil
	})
	if fileCount > 512 {
		fail("%d files in claude-plugin/ (limit 512)", fileCount)
	}

	// Manifest plugin.json.
	manifestPath := filepath.Join(bundle, ".claude-plugin/plugin.json")
	if mInfo, err := os.Lstat(manifestPath); err != nil || !mInfo.Mode().IsRegular() {
		fail("claude-plugin/.claude-plugin/plugin.json must be a regular file")
	} else if doc, err := readJSONObject(manifestPath); err != nil {
		fail("plugin.json is not valid JSON: %v", err)
	} else {
		name := jsonStringField(doc, "name")
		if !pluginNameStrictRE.MatchString(name) {
			fail("plugin name %q must be lowercase letters, digits and hyphens", name)
		}
		for _, field := range []string{"description", "version", "author", "license"} {
			v, ok := doc[field]
			if !ok || v == nil || v == "" {
				fail("plugin.json lacks %s", field)
			}
		}
	}

	// README & LICENSE.
	readmePath := filepath.Join(bundle, "README.md")
	if raw, err := os.ReadFile(readmePath); err != nil {
		fail("claude-plugin/README.md is missing")
	} else {
		text := string(raw)
		words := countWordsOutsideFences(text)
		if words < 40 {
			fail("claude-plugin/README.md has %d words outside code blocks (needs >= 40)", words)
		}
		if !strings.Contains(text, "https://osauer.dev/canary/privacy/") {
			fail("claude-plugin/README.md must link https://osauer.dev/canary/privacy/")
		}
		flat := strings.ReplaceAll(text, "\n", " ")
		if !pluginTokenToIBKRRE.MatchString(flat) {
			fail("claude-plugin/README.md must state that the statement token goes only to IBKR")
		}
		if strings.Contains(strings.ToLower(text), "user's credential") {
			fail("claude-plugin/README.md says \"user's credential\"; name the statement token explicitly")
		}
	}
	if _, err := os.Stat(filepath.Join(bundle, "LICENSE")); err != nil {
		fail("claude-plugin/LICENSE is missing")
	}

	// Icon checks.
	iconPath := filepath.Join(bundle, ".claude-plugin/icon.png")
	if err := checkPluginIcon(iconPath); err != nil {
		fail("%v", err)
	}

	// Shell script checks (credential-like identifiers, manifest reads, env dumps, shebangs).
	for _, sp := range shellScripts {
		rel, _ := filepath.Rel(bundle, sp)
		rel = filepath.ToSlash(rel)
		raw, _ := os.ReadFile(sp)
		lines := strings.Split(string(raw), "\n")
		inHooksOrScripts := strings.HasPrefix(rel, "hooks/") || strings.HasPrefix(rel, "scripts/")
		if inHooksOrScripts && len(lines) > 0 && strings.HasPrefix(rel, "hooks/") && strings.Contains(lines[0], "env") {
			fail("%s starts with an env shebang; hooks.json runs it with bash", rel)
		}
		for idx, line := range lines {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "#") {
				continue
			}
			for _, hit := range pluginCredVarRE.FindAllString(line, -1) {
				fail("%s has credential-like identifier %q", rel, hit)
			}
			if inHooksOrScripts && pluginEnvDumpRE.MatchString(line) {
				fail("%s:%d reads like an environment dump: %s", rel, idx+1, trimmed)
			}
		}
	}

	// Nothing under hooks/ or scripts/ names the manifest folder: every file
	// and every line, a hooks.json command and a comment included.
	for _, dir := range []string{"hooks", "scripts"} {
		_ = filepath.WalkDir(filepath.Join(bundle, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			raw, _ := os.ReadFile(path)
			rel, _ := filepath.Rel(bundle, path)
			for idx, line := range strings.Split(string(raw), "\n") {
				if strings.Contains(line, ".claude-plugin") {
					fail("script reads the plugin manifest: %s:%d", filepath.ToSlash(rel), idx+1)
				}
			}
			return nil
		})
	}

	// SKILL.md YAML frontmatter checks.
	for _, sk := range skillFiles {
		rel, _ := filepath.Rel(bundle, sk)
		raw, _ := os.ReadFile(sk)
		if err := validatePlainFrontmatter(string(raw)); err != nil {
			fail("%s: %v", filepath.ToSlash(rel), err)
		}
	}

	// .mcp.json & hooks.json command checks + runtime probes.
	checkCmd := func(where, cmd string) {
		stripped := strings.ReplaceAll(cmd, "${CLAUDE_PLUGIN_ROOT}", "")
		if strings.Contains(stripped, "$") {
			fail("%s command uses a variable other than ${CLAUDE_PLUGIN_ROOT}: %s", where, cmd)
		}
		if strings.Contains(cmd, "..") {
			fail("%s command climbs out of plugin folder: %s", where, cmd)
		}
		if pluginLauncherPkgRE.MatchString(cmd) {
			fail("%s command runs a package launcher: %s", where, cmd)
		}
		for _, m := range pluginRootRefRE.FindAllStringSubmatch(cmd, -1) {
			if m[1] != "" {
				if _, err := os.Stat(filepath.Join(bundle, filepath.FromSlash(m[1]))); err != nil {
					fail("%s command names missing file ${CLAUDE_PLUGIN_ROOT}/%s", where, m[1])
				}
			}
		}
	}

	var mcpDoc struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if raw, err := os.ReadFile(filepath.Join(bundle, ".mcp.json")); err != nil || json.Unmarshal(raw, &mcpDoc) != nil || len(mcpDoc.MCPServers) == 0 {
		fail(".mcp.json declares no MCP server")
	} else {
		for srv, cfg := range mcpDoc.MCPServers {
			checkCmd(".mcp.json "+srv, cfg.Command)
			if rel, ok := strings.CutPrefix(cfg.Command, "${CLAUDE_PLUGIN_ROOT}/"); !ok {
				fail(".mcp.json %s must execute ${CLAUDE_PLUGIN_ROOT}/... directly, got %q", srv, cfg.Command)
			} else if st, err := os.Stat(filepath.Join(bundle, filepath.FromSlash(rel))); err != nil || st.Mode()&0o111 == 0 {
				fail(".mcp.json %s target %s is not executable", srv, cfg.Command)
			}
			checkCmd(".mcp.json "+srv+" args", strings.Join(cfg.Args, " "))
		}
	}

	var hooksDoc struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	hooksPath := filepath.Join(bundle, "hooks/hooks.json")
	if raw, err := os.ReadFile(hooksPath); err != nil || json.Unmarshal(raw, &hooksDoc) != nil || hooksDoc.Hooks == nil {
		fail("claude-plugin/hooks/hooks.json lacks a top-level hooks object")
	} else {
		for _, groups := range hooksDoc.Hooks {
			for _, g := range groups {
				for _, h := range g.Hooks {
					checkCmd("hooks.json", h.Command)
				}
			}
		}
		for _, g := range hooksDoc.Hooks["PreToolUse"] {
			for _, h := range g.Hooks {
				if m := pluginRootRefRE.FindStringSubmatch(h.Command); m != nil && m[1] != "" {
					entryPath := filepath.Join(bundle, filepath.FromSlash(m[1]))
					if entryRaw, err := os.ReadFile(entryPath); err == nil {
						entryStr := string(entryRaw)
						if pluginPreToolBannedRE.MatchString(entryStr) || strings.Contains(entryStr, `\`) {
							fail("%s: PreToolUse entry contains banned token or backslash escape", m[1])
						}
						for line := range strings.SplitSeq(entryStr, "\n") {
							t := strings.TrimSpace(line)
							if t == "" || strings.HasPrefix(t, "#") {
								continue
							}
							if !strings.HasSuffix(t, ">&2") {
								fail("%s: PreToolUse entry line does not end in >&2: %s", m[1], line)
							}
						}
					}
				}
			}
		}
		// Runtime probe of PreToolUse hook.
		if pre := hooksDoc.Hooks["PreToolUse"]; len(pre) > 0 && len(pre[0].Hooks) > 0 {
			if err := probePluginPreToolUseHook(bundle, pre[0].Hooks[0].Command); err != nil {
				fail("%v", err)
			}
		} else {
			fail("hooks.json has no PreToolUse command")
		}
	}

	// Runtime probe of launcher script.
	launcherPath := filepath.Join(bundle, "scripts/canary-mcp.sh")
	if err := probePluginLauncher(bundle, launcherPath); err != nil {
		fail("%v", err)
	}

	// Site privacy notice check.
	privRaw, err := os.ReadFile(filepath.Join(root, "site/privacy/index.html"))
	if err != nil {
		fail("site/privacy/index.html is missing (https://osauer.dev/canary/privacy/)")
	} else if !bytes.Contains(privRaw, []byte("github.com/osauer/canary/blob/main/PRIVACY.md")) {
		fail("site/privacy/index.html must link to PRIVACY.md")
	}

	if len(problems) > 0 {
		return fmt.Errorf("plugin-listing failed with %d problem(s):\n  - %s", len(problems), strings.Join(problems, "\n  - "))
	}
	return nil
}

func countWordsOutsideFences(md string) int {
	inFence := false
	words := 0
	for line := range strings.SplitSeq(md, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			inFence = !inFence
			continue
		}
		if !inFence {
			words += len(strings.Fields(line))
		}
	}
	return words
}

func checkPluginIcon(iconPath string) error {
	raw, err := os.ReadFile(iconPath)
	if err != nil {
		return errors.New(".claude-plugin/icon.png is missing")
	}
	if len(raw) >= 2097152 {
		return errors.New(".claude-plugin/icon.png must be under 2 MB")
	}
	pngSig := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	if len(raw) < 24 || !bytes.Equal(raw[:8], pngSig) {
		return errors.New(".claude-plugin/icon.png is not a valid PNG")
	}
	w := int(binary.BigEndian.Uint32(raw[16:20]))
	h := int(binary.BigEndian.Uint32(raw[20:24]))
	if w != h || w < 512 || w > 2048 {
		return fmt.Errorf(".claude-plugin/icon.png is %dx%d; directory requires square 512..2048 px", w, h)
	}
	var joined bytes.Buffer
	var cur bytes.Buffer
	flushRun := func() error {
		if cur.Len() >= 4 {
			s := cur.String()
			switch s {
			case "IHDR", "PLTE", "IDAT", "IEND":
			default:
				return fmt.Errorf(".claude-plugin/icon.png has readable text %q", s)
			}
		}
		cur.Reset()
		return nil
	}
	for _, b := range raw {
		if b >= 0x20 && b <= 0x7e {
			cur.WriteByte(b)
			joined.WriteByte(b)
		} else if err := flushRun(); err != nil {
			return err
		}
	}
	if err := flushRun(); err != nil {
		return err
	}
	if hits := pluginIconBadWordsRE.FindAllString(joined.String(), 3); len(hits) > 0 {
		return fmt.Errorf(".claude-plugin/icon.png printable bytes spell %v", hits)
	}
	return nil
}

func validatePlainFrontmatter(text string) error {
	lines := strings.Split(text, "\n")
	if len(lines) == 0 || lines[0] != "---" {
		return nil
	}
	block := false
	for i := 1; i < len(lines); i++ {
		line := lines[i]
		if line == "---" {
			return nil
		}
		if yamlKeyLineRE.MatchString(line) {
			block = yamlBlockScalarRE.MatchString(line)
			continue
		}
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "- ") {
			continue
		}
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') && !block {
			return fmt.Errorf("frontmatter line continues a plain value: %s", line)
		}
	}
	return nil
}

func probePluginLauncher(bundle, launcherPath string) error {
	st, err := os.Stat(launcherPath)
	if err != nil || st.Mode()&0o111 == 0 {
		return errors.New("claude-plugin/scripts/canary-mcp.sh is missing or not executable")
	}
	tmp, err := os.MkdirTemp("", "canary-plugin-launcher-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	fakeBin := filepath.Join(tmp, "canary")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nprintf 'fake:%s\\n' \"$1\"\n"), 0o755); err != nil {
		return err
	}
	cmd := exec.Command(launcherPath)
	cmd.Env = []string{
		"HOME=" + filepath.Join(tmp, "home"),
		"PATH=/usr/bin:/bin",
		"CLAUDE_PLUGIN_ROOT=" + bundle,
		"CANARY_BIN=" + fakeBin,
	}
	out, _ := cmd.CombinedOutput()
	if got := strings.TrimSpace(string(out)); got != "fake:mcp" {
		return fmt.Errorf("launcher executed directly printed %q, want \"fake:mcp\"", got)
	}
	return nil
}

func probePluginPreToolUseHook(bundle, hookCommand string) error {
	tmp, err := os.MkdirTemp("", "canary-plugin-hook-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	shellCmd := strings.ReplaceAll(hookCommand, "${CLAUDE_PLUGIN_ROOT}", "$CLAUDE_PLUGIN_ROOT")
	runHook := func(payload string) (int, string, string) {
		cmd := exec.Command("bash", "-c", shellCmd)
		cmd.Env = append(os.Environ(), "HOME="+tmp, "CLAUDE_PLUGIN_ROOT="+bundle)
		cmd.Stdin = strings.NewReader(payload)
		var outB, errB bytes.Buffer
		cmd.Stdout = &outB
		cmd.Stderr = &errB
		err := cmd.Run()
		code := 0
		if err != nil {
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				code = exitErr.ExitCode()
			} else {
				code = 1
			}
		}
		return code, outB.String(), errB.String()
	}
	if code, out, _ := runHook(`{"tool_name":"Bash","tool_input":{"command":"ls -la"}}`); code != 0 || out != "" {
		return fmt.Errorf("PreToolUse hook on plain command returned exit=%d stdout=%q, want exit=0 empty stdout", code, out)
	}
	if code, out, errStr := runHook(`{"tool_name":"Bash","tool_input":{"command":"canary rules policy set max_position_pct=50"}}`); code != 2 || out != "" || !strings.Contains(errStr, "blocked") {
		return fmt.Errorf("PreToolUse hook on rulebook edit returned exit=%d stdout=%q stderr=%q, want exit=2 'blocked' on stderr", code, out, errStr)
	}
	return nil
}
