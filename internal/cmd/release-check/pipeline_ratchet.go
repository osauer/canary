// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Test-surface ceilings: these only shrink (or hold steady). Raising a ceiling
// requires an explicit owner decision. Initialized to baseline until Phase 2
// cuts land, then ratcheted down to the reduced footprint.
const (
	maxTrackedGoTestFiles = 1488
	maxTrackedGoTestLOC   = 272473
	maxTrackedGoldenLOC   = 5378
	minRegressionSpine    = 32
)

var (
	continueOnErrorTrueRE = regexp.MustCompile(`(?i)^\s*continue-on-error\s*:\s*true\b`)
	swallowedGateCmdRE    = regexp.MustCompile(`(?:\bmake\b|\bgo\s+(?:test|vet)\b)[^\n#]*\|\|\s*(?:true|:)\b`)
	pkgTradingTestRE      = map[string]*regexp.Regexp{
		"pkg/ibkr":     regexp.MustCompile(`(?i)go:build[ \t]+.*trading|tradingEnabled|ErrTradingDisabled|Submit(?:Paper)?Order|Submit(?:Paper)?StockEntryStop|Cancel(?:Paper)?Order|PlaceOrder|ModifyOrder|ExerciseOptions|PreviewOrderWhatIf|StageOrder`),
		"internal/cli": regexp.MustCompile(`(?i)go:build[ \t]+.*trading|updateTradingBuild|TestUpdate|Trading`),
		"internal/mcp": regexp.MustCompile(`(?i)go:build[ \t]+.*trading|mcpTradingBuild|TestNoTradingTools|TestParity|visibleTools|activation`),
	}
)

// cmdPipelineRatchet enforces anti-weakening invariants across .github/workflows/ci.yml,
// Makefile, scripts/regression-spine.tsv, and the repository's test-surface budget.
func cmdPipelineRatchet(args []string, stdout io.Writer) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("usage: release-check pipeline-ratchet")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	ciRaw, err := os.ReadFile(filepath.Join(root, ".github/workflows/ci.yml"))
	if err != nil {
		return 1, err
	}
	mkRaw, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		return 1, err
	}
	spineRaw, err := os.ReadFile(filepath.Join(root, "scripts/regression-spine.tsv"))
	if err != nil {
		return 1, err
	}
	var problems []string
	problems = append(problems, checkCIWorkflowAntiWeakening(string(ciRaw))...)
	problems = append(problems, checkMakefileAntiWeakening(string(mkRaw))...)
	contractProblems, err := checkReleaseCIContract(root)
	if err != nil {
		return 1, err
	}
	problems = append(problems, contractProblems...)
	if n := countRegressionSpineCases(string(spineRaw)); n < minRegressionSpine {
		problems = append(problems, fmt.Sprintf("scripts/regression-spine.tsv has %d cases, below ratchet floor %d", n, minRegressionSpine))
	}
	stats, err := measureTrackedTestSurface(root)
	if err != nil {
		return 1, err
	}
	if stats.testFiles > maxTrackedGoTestFiles {
		problems = append(problems, fmt.Sprintf("tracked *_test.go file count %d exceeds ceiling %d", stats.testFiles, maxTrackedGoTestFiles))
	}
	if stats.testLOC > maxTrackedGoTestLOC {
		problems = append(problems, fmt.Sprintf("tracked *_test.go LOC %d exceeds ceiling %d", stats.testLOC, maxTrackedGoTestLOC))
	}
	if stats.goldenLOC > maxTrackedGoldenLOC {
		problems = append(problems, fmt.Sprintf("tracked CLI golden LOC %d exceeds ceiling %d", stats.goldenLOC, maxTrackedGoldenLOC))
	}
	if len(problems) > 0 {
		return 1, errors.New(strings.Join(problems, "\n"))
	}
	fmt.Fprintf(stdout, "pipeline-ratchet: OK (tests=%d files/%d LOC, goldens=%d LOC, spine=%d cases)\n",
		stats.testFiles, stats.testLOC, stats.goldenLOC, countRegressionSpineCases(string(spineRaw)))
	return 0, nil
}

func checkCIWorkflowAntiWeakening(ciYAML string) []string {
	var problems []string
	for idx, line := range strings.Split(ciYAML, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if continueOnErrorTrueRE.MatchString(line) {
			problems = append(problems, fmt.Sprintf(".github/workflows/ci.yml:%d: continue-on-error: true is forbidden in ci.yml", idx+1))
		}
		if swallowedGateCmdRE.MatchString(line) {
			problems = append(problems, fmt.Sprintf(".github/workflows/ci.yml:%d: swallowing gate failure with '|| true' or '|| :' is forbidden", idx+1))
		}
	}
	return problems
}

var workflowJobNameRE = regexp.MustCompile(`(?m)^    name: (.+)$`)

// checkReleaseCIContract compares the jobs the release waits for with the jobs
// the workflows define. release-ci-wait refuses any difference, but only after
// the candidate has been pushed; this finds it before.
func checkReleaseCIContract(root string) ([]string, error) {
	const path = "scripts/release-ci-contract.json"
	raw, err := os.ReadFile(filepath.Join(root, path))
	if err != nil {
		return nil, err
	}
	var contract struct {
		Workflows []struct {
			File string   `json:"file"`
			Jobs []string `json:"jobs"`
		} `json:"workflows"`
	}
	if err := json.Unmarshal(raw, &contract); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var problems []string
	for _, workflow := range contract.Workflows {
		source, err := os.ReadFile(filepath.Join(root, ".github/workflows", workflow.File))
		if err != nil {
			return nil, err
		}
		var defined []string
		for _, match := range workflowJobNameRE.FindAllStringSubmatch(string(source), -1) {
			defined = append(defined, strings.TrimSpace(match[1]))
		}
		slices.Sort(defined)
		required := slices.Sorted(slices.Values(workflow.Jobs))
		if !slices.Equal(defined, required) {
			problems = append(problems, fmt.Sprintf("%s: jobs of %s are %q, the workflow defines %q", path, workflow.File, required, defined))
		}
	}
	return problems, nil
}

var guardedMakefileTargets = map[string]bool{
	"check": true, "check-static": true, "check-fast": true, "test": true,
	"test-pkg": true, "test-support": true, "test-internal": true,
	"test-daemon-default": true, "test-daemon-trading": true, "test-integration": true,
	"vet-check": true, "staticcheck-check": true, "regression-spine-check": true,
	"agent-config-check": true, "account-data-check": true, "parity-check": true,
}

func checkMakefileAntiWeakening(makefile string) []string {
	var problems []string
	currentTarget := ""
	for idx, line := range strings.Split(makefile, "\n") {
		if !strings.HasPrefix(line, "\t") {
			if name, _, ok := strings.Cut(line, ":"); ok && !strings.HasPrefix(strings.TrimSpace(name), "#") && !strings.ContainsAny(name, " \t=") {
				currentTarget = strings.TrimSpace(name)
			} else if strings.TrimSpace(line) != "" && !strings.HasPrefix(strings.TrimSpace(line), "#") {
				currentTarget = ""
			}
			continue
		}
		if !guardedMakefileTargets[currentTarget] {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "@#") {
			continue
		}
		if swallowedGateCmdRE.MatchString(line) {
			problems = append(problems, fmt.Sprintf("Makefile:%d (%s): swallowing gate failure with '|| true' or '|| :' is forbidden", idx+1, currentTarget))
		}
	}
	return problems
}

func countRegressionSpineCases(tsv string) int {
	n := 0
	for line := range strings.SplitSeq(tsv, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		n++
	}
	return n
}

type testSurfaceStats struct {
	testFiles int
	testLOC   int
	goldenLOC int
}

func measureTrackedTestSurface(root string) (testSurfaceStats, error) {
	out, err := execCmd(root, "git", "ls-files", "-z", "*_test.go", "internal/cli/testdata/golden*")
	if err != nil {
		return testSurfaceStats{}, err
	}
	var stats testSurfaceStats
	for rel := range strings.SplitSeq(out, "\x00") {
		if rel == "" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return testSurfaceStats{}, err
		}
		lines := bytes.Count(raw, []byte{'\n'})
		if len(raw) > 0 && raw[len(raw)-1] != '\n' {
			lines++
		}
		if strings.HasSuffix(rel, "_test.go") {
			stats.testFiles++
			stats.testLOC += lines
		} else if strings.HasPrefix(rel, "internal/cli/testdata/golden") {
			stats.goldenLOC += lines
		}
	}
	return stats, nil
}

// cmdTradingRunRegex prints a `^(TestA|TestB)$` regex for `-tags trading` runs
// of pkg/ibkr, internal/cli, or internal/mcp containing only tests whose files
// depend on trading-tagged symbols, eliminating redundant double execution.
func cmdTradingRunRegex(args []string, stdout io.Writer) (int, error) {
	if len(args) != 1 {
		return 2, errors.New("usage: release-check trading-run-regex <pkg-dir>")
	}
	dir := strings.TrimPrefix(filepath.ToSlash(args[0]), "./")
	re, ok := pkgTradingTestRE[dir]
	if !ok {
		return 1, fmt.Errorf("trading-run-regex: unsupported package %q", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 1, err
	}
	seen := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return 1, err
		}
		text := string(raw)
		// Exclude !trading-only files which are not compiled under -tags trading.
		if strings.Contains(text, "//go:build !trading") {
			continue
		}
		if !re.MatchString(text) {
			continue
		}
		for line := range strings.SplitSeq(text, "\n") {
			if m := goTestFuncLineRE.FindStringSubmatch(line); m != nil && m[1] != "TestMain" {
				seen[m[1]] = true
			}
		}
	}
	names := make([]string, 0, len(seen))
	for k := range seen {
		names = append(names, k)
	}
	slices.Sort(names)
	if len(names) == 0 {
		return 1, fmt.Errorf("trading-run-regex: no trading-sensitive tests matched in %s", dir)
	}
	fmt.Fprintf(stdout, "^(%s)$\n", strings.Join(names, "|"))
	return 0, nil
}

// cmdInternalTestSplit partitions ./internal/... (excluding ./internal/daemon)
// into --pure (listed in tools/canaryvet/non_race_packages.txt, statically
// verified to have zero concurrency by canaryvet's racecoverage pass) and
// --race (all other internal packages).
func cmdInternalTestSplit(args []string, stdout io.Writer) (int, error) {
	if len(args) != 1 || (args[0] != "--pure" && args[0] != "--race") {
		return 2, errors.New("usage: release-check internal-test-split --pure|--race")
	}
	wantPure := args[0] == "--pure"
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	raw, err := os.ReadFile(filepath.Join(root, "tools/canaryvet/non_race_packages.txt"))
	if err != nil {
		return 1, err
	}
	pureSet := map[string]bool{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		line, _, _ = strings.Cut(line, "#")
		if p := strings.TrimSpace(line); p != "" {
			pureSet[p] = true
		}
	}
	listOut, err := execCmd(root, "go", "list", "./internal/...")
	if err != nil {
		return 1, err
	}
	modPath := ""
	for line := range strings.SplitSeq(listOut, "\n") {
		pkg := strings.TrimSpace(line)
		if pkg == "" {
			continue
		}
		if modPath == "" {
			if idx := strings.Index(pkg, "/internal/"); idx > 0 {
				modPath = pkg[:idx+1]
			}
		}
		rel := strings.TrimPrefix(pkg, modPath)
		if rel == "internal/daemon" {
			continue
		}
		if pureSet[rel] == wantPure {
			fmt.Fprintln(stdout, pkg)
		}
	}
	return 0, nil
}

// cmdStoreCompatNeeded exits 0 when daemon persistence / store-compat paths
// changed since the previous release tag (or when baseline cannot be determined),
// and exits 1 when no persistence/daemon code changed.
func cmdStoreCompatNeeded(args []string, stdout io.Writer) (int, error) {
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	prev := ""
	if len(args) == 1 {
		prev = strings.TrimSpace(args[0])
	}
	if prev == "" {
		from := "HEAD"
		if _, err := execCmd(root, "git", "describe", "--tags", "--exact-match", "--match", "v[0-9]*", from); err == nil {
			from += "^"
		}
		out, err := execCmd(root, "git", "describe", "--tags", "--abbrev=0", "--match", "v[0-9]*", from)
		if err != nil {
			fmt.Fprintln(stdout, "store-compat-needed: no previous release tag; running conservatively")
			return 0, nil
		}
		prev = strings.TrimSpace(out)
	}
	diffOut, err := execCmd(root, "git", "diff", "--name-only", prev+"..HEAD")
	if err != nil {
		return 0, nil
	}
	for file := range strings.SplitSeq(diffOut, "\n") {
		file = strings.TrimSpace(file)
		if file == "" || strings.HasSuffix(file, "_test.go") {
			continue
		}
		if file == "go.mod" || file == "go.sum" || strings.HasPrefix(file, "internal/daemon/") || strings.HasPrefix(file, "internal/cmd/store-compat/") {
			fmt.Fprintf(stdout, "store-compat-needed: %s changed since %s\n", file, prev)
			return 0, nil
		}
	}
	fmt.Fprintf(stdout, "store-compat-needed: no daemon/store files changed since %s\n", prev)
	return 1, nil
}

// cmdCandidateReceipt writes or verifies a local SHA+tree+version-anchored
// receipt proving _release-checks passed for this exact committed HEAD during
// make release-candidate, so make release does not replay the identical local
// checks a second time.
func cmdCandidateReceipt(args []string, stdout io.Writer) (int, error) {
	if len(args) != 2 || (args[0] != "write" && args[0] != "verify") {
		return 2, errors.New("usage: release-check candidate-receipt <write|verify> <version>")
	}
	action, version := args[0], args[1]
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	commonDir, err := execCmd(root, "git", "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return 1, err
	}
	sha, err := execCmd(root, "git", "rev-parse", "HEAD")
	if err != nil {
		return 1, err
	}
	tree, err := execCmd(root, "git", "rev-parse", "HEAD^{tree}")
	if err != nil {
		return 1, err
	}
	sha, tree = strings.TrimSpace(sha), strings.TrimSpace(tree)
	sum := sha256.Sum256([]byte(sha + "\n" + tree + "\n" + version + "\n"))
	want := fmt.Sprintf("sha=%s\ntree=%s\nversion=%s\ndigest=%s\n", sha, tree, version, hex.EncodeToString(sum[:]))
	dir := filepath.Join(strings.TrimSpace(commonDir), "release-candidate-proven")
	path := filepath.Join(dir, sha+".receipt")
	if action == "write" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return 1, err
		}
		if err := os.WriteFile(path, []byte(want), 0o600); err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "candidate-receipt: recorded local proof for %s at %s\n", version, sha[:12])
		return 0, nil
	}
	got, err := os.ReadFile(path)
	if err != nil {
		return 1, fmt.Errorf("no candidate receipt for %s at %s", version, sha[:12])
	}
	if string(got) != want {
		return 1, fmt.Errorf("candidate receipt mismatch for %s at %s", version, sha[:12])
	}
	fmt.Fprintf(stdout, "candidate-receipt: verified local proof for %s at %s (skipping duplicate _release-checks)\n", version, sha[:12])
	return 0, nil
}
