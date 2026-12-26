// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var ciMakeTargetRE = regexp.MustCompile(`^[ \t]*(?:-[ \t]*)?(?:run:[ \t]*)?make ([a-z0-9-]+)`)

// cmdCIGateScope ensures every `make <target>` invoked by .github/workflows/ci.yml
// is either `check` itself, a check test leg, or explicitly listed in CI_ONLY_TARGETS.
func cmdCIGateScope(args []string, stdout io.Writer) (int, error) {
	if len(args) < 2 {
		return 2, errors.New("usage: release-check ci-gate-scope <ci.yml> <allowed-targets>")
	}
	raw, err := os.ReadFile(args[0])
	if err != nil {
		return 1, err
	}
	missing, err := findUnscopedCITargets(string(raw), args[1:])
	if err != nil {
		return 1, err
	}
	if len(missing) > 0 {
		return 1, fmt.Errorf("ci.yml runs make targets that make check does not: %s\nadd each to CHECK_TEST_LEGS, or to CI_ONLY_TARGETS with the reason check skips it", strings.Join(missing, " "))
	}
	_ = stdout
	return 0, nil
}

func findUnscopedCITargets(ciYAML string, allowed []string) ([]string, error) {
	allowSet := make(map[string]bool, len(allowed)+1)
	allowSet["check"] = true
	for _, t := range allowed {
		for f := range strings.FieldsSeq(t) {
			allowSet[f] = true
		}
	}
	seen := map[string]bool{}
	var ran []string
	for line := range strings.SplitSeq(ciYAML, "\n") {
		m := ciMakeTargetRE.FindStringSubmatch(line)
		if m != nil && !seen[m[1]] {
			seen[m[1]] = true
			ran = append(ran, m[1])
		}
	}
	slices.Sort(ran)
	if len(ran) == 0 {
		return nil, errors.New("no make targets found in ci.yml")
	}
	var missing []string
	for _, t := range ran {
		if !allowSet[t] {
			missing = append(missing, t)
		}
	}
	return missing, nil
}

// cmdDocsSync verifies every generated reference Markdown page and policy-help Go file
// matches its generator output byte-for-byte.
func cmdDocsSync(args []string, stdout io.Writer) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("usage: release-check docs-sync")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	tmp, err := os.MkdirTemp("", "canary-docs-sync-*")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(tmp)

	targets := []struct {
		pkg       string
		extraFlag string
		checkedIn string
		outName   string
	}{
		{"./internal/cmd/docgen/config-ref", "", "docs/reference/config.md", "config-ref.md"},
		{"./internal/cmd/docgen/mcp-tools", "", "docs/reference/mcp-tools.md", "mcp-tools.md"},
		{"./internal/cmd/docgen/cli-ref", "", "docs/reference/cli.md", "cli-ref.md"},
		{"./internal/cmd/docgen/edge-flex", "", "docs/reference/edge-flex.md", "edge-flex.md"},
		{"./internal/cmd/docgen/broker-coverage", "", "internal-docs/design/broker-coverage.md", "broker-coverage.md"},
		{"./internal/cmd/docgen/config-ref", "-policy-help", "internal/daemon/policyfiles/help_generated.go", "policy-help.go"},
	}

	var drifted []string
	for _, t := range targets {
		outPath := filepath.Join(tmp, t.outName)
		runArgs := []string{"run", t.pkg}
		if t.extraFlag != "" {
			runArgs = append(runArgs, t.extraFlag)
		}
		runArgs = append(runArgs, "-o", outPath)
		if _, err := execCmd(root, "go", runArgs...); err != nil {
			return 1, err
		}
		want, err := os.ReadFile(outPath)
		if err != nil {
			return 1, err
		}
		refPath := filepath.Join(root, filepath.FromSlash(t.checkedIn))
		got, err := os.ReadFile(refPath)
		if err != nil {
			return 1, err
		}
		if !bytes.Equal(got, want) {
			fmt.Fprintf(stdout, "docs-check: %s out of date; run `make docs-regen`\n", t.checkedIn)
			diffCmd := exec.Command("diff", "-u", refPath, outPath)
			diffOut, _ := diffCmd.CombinedOutput()
			_, _ = stdout.Write(diffOut)
			drifted = append(drifted, t.checkedIn)
		}
	}
	if len(drifted) > 0 {
		return 1, fmt.Errorf("generated documentation out of sync: %s", strings.Join(drifted, ", "))
	}
	return 0, nil
}

// cmdTradingScope ensures TRADING_*_TESTS in Makefile lists the exact set of tracked Go packages
// whose source or test file sets differ under `-tags trading`.
func cmdTradingScope(args []string) (int, error) {
	if len(args) == 0 {
		return 2, errors.New("usage: release-check trading-scope <pkg-patterns>")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	defPkgs, err := execCmd(root, "./scripts/go-tracked-packages.sh", "./...")
	if err != nil {
		return 1, err
	}
	trdPkgs, err := execCmd(root, "./scripts/go-tracked-packages.sh", "-tags", "trading", "./...")
	if err != nil {
		return 1, err
	}
	pkgSet := map[string]bool{}
	for p := range strings.FieldsSeq(defPkgs + "\n" + trdPkgs) {
		pkgSet[p] = true
	}
	var allPkgs []string
	for p := range pkgSet {
		allPkgs = append(allPkgs, p)
	}
	slices.Sort(allPkgs)

	const tmpl = "{{.ImportPath}} {{.GoFiles}} {{.CgoFiles}} {{.EmbedFiles}} {{.TestGoFiles}} {{.XTestGoFiles}}"
	defList, err := execCmd(root, "go", append([]string{"list", "-e", "-f", tmpl}, allPkgs...)...)
	if err != nil {
		return 1, err
	}
	trdList, err := execCmd(root, "go", append([]string{"list", "-e", "-tags", "trading", "-f", tmpl}, allPkgs...)...)
	if err != nil {
		return 1, err
	}
	defByPkg := parseGoListLines(defList)
	trdByPkg := parseGoListLines(trdList)

	var differs []string
	allSeen := map[string]bool{}
	for k := range defByPkg {
		allSeen[k] = true
	}
	for k := range trdByPkg {
		allSeen[k] = true
	}
	for k := range allSeen {
		if defByPkg[k] != trdByPkg[k] {
			differs = append(differs, k)
		}
	}
	slices.Sort(differs)

	var patterns []string
	for _, a := range args {
		for f := range strings.FieldsSeq(a) {
			patterns = append(patterns, f)
		}
	}
	listedOut, err := execCmd(root, "go", append([]string{"list"}, patterns...)...)
	if err != nil {
		return 1, err
	}
	listed := nonEmptyLines(listedOut)
	slices.Sort(listed)

	if !slices.Equal(differs, listed) {
		return 1, fmt.Errorf("packages differing under -tags trading (%v) != Makefile TRADING_*_TESTS (%v)", differs, listed)
	}
	return 0, nil
}

func parseGoListLines(out string) map[string]string {
	m := map[string]string{}
	for _, line := range nonEmptyLines(out) {
		pkg, rest, _ := strings.Cut(line, " ")
		m[pkg] = rest
	}
	return m
}

// cmdPagesCoverage generates pkg/ibkr and pkg/futu HTML coverage reports and shields JSON badges.
func cmdPagesCoverage(args []string, stdout io.Writer) (int, error) {
	outDir := "dist/pages/coverage"
	if len(args) == 1 {
		outDir = args[0]
	} else if len(args) > 1 {
		return 2, errors.New("usage: release-check pages-coverage [out-dir]")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	absOut := outDir
	if !filepath.IsAbs(absOut) {
		absOut = filepath.Join(root, filepath.FromSlash(outDir))
	}
	if err := os.MkdirAll(absOut, 0o755); err != nil {
		return 1, err
	}

	specs := []struct {
		name     string
		testArgs []string
	}{
		{"ibkr", []string{"test", "-count=1", "-coverprofile=" + filepath.Join(absOut, "pkg-ibkr.cov"), "./pkg/ibkr/..."}},
		{"futu", []string{"test", "-count=1", "-coverpkg=./pkg/futu", "-coverprofile=" + filepath.Join(absOut, "pkg-futu.cov"), "./pkg/futu"}},
	}
	for _, sp := range specs {
		if _, err := execCmd(root, "go", sp.testArgs...); err != nil {
			return 1, err
		}
		covFile := filepath.Join(absOut, "pkg-"+sp.name+".cov")
		htmlFile := filepath.Join(absOut, "pkg-"+sp.name+".html")
		if _, err := execCmd(root, "go", "tool", "cover", "-html="+covFile, "-o", htmlFile); err != nil {
			return 1, err
		}
		fnOut, err := execCmd(root, "go", "tool", "cover", "-func="+covFile)
		if err != nil {
			return 1, err
		}
		pct, badge, err := formatCoverageBadge(sp.name, fnOut)
		if err != nil {
			return 1, err
		}
		if err := atomicWriteRegular(filepath.Join(absOut, "pkg-"+sp.name+".json"), []byte(badge), 0o644); err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "pages-coverage: pkg/%s %s -> %s/\n", sp.name, pct, outDir)
	}
	return 0, nil
}

func formatCoverageBadge(pkgName, coverFuncOut string) (string, string, error) {
	var pct string
	for _, line := range nonEmptyLines(coverFuncOut) {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == "total:" {
			pct = fields[len(fields)-1]
		}
	}
	if pct == "" {
		return "", "", fmt.Errorf("missing total: line in go tool cover output for pkg/%s", pkgName)
	}
	trimmed := strings.TrimSuffix(pct, "%")
	wholeStr, _, _ := strings.Cut(trimmed, ".")
	n, err := strconv.Atoi(wholeStr)
	if err != nil {
		return "", "", fmt.Errorf("unparseable coverage percentage %q: %w", pct, err)
	}
	color := "red"
	if n >= 80 {
		color = "brightgreen"
	} else if n >= 60 {
		color = "yellow"
	}
	badge := fmt.Sprintf("{\"schemaVersion\":1,\"label\":\"pkg/%s coverage\",\"message\":\"%s\",\"color\":\"%s\"}\n", pkgName, pct, color)
	return pct, badge, nil
}

// cmdMainCandidate asserts that origin/<branch> currently points at exact local HEAD.
func cmdMainCandidate(args []string) (int, error) {
	if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
		return 2, errors.New("usage: release-check main-candidate <branch>")
	}
	branch := args[0]
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	if _, err := cmdOrigin(nil, io.Discard); err != nil {
		return 1, err
	}
	headOut, err := execCmd(root, "git", "rev-parse", "HEAD")
	if err != nil {
		return 1, err
	}
	sha := strings.TrimSpace(headOut)
	ref := "refs/heads/" + branch
	remoteLine, err := execCmd(root, "git", "ls-remote", "--exit-code", "--refs", "origin", ref)
	if err != nil {
		return 1, fmt.Errorf("cannot resolve origin/%s: %w", branch, err)
	}
	fields := strings.Fields(remoteLine)
	if len(fields) != 2 || fields[1] != ref {
		return 1, fmt.Errorf("malformed origin/%s response: %q", branch, strings.TrimSpace(remoteLine))
	}
	if fields[0] != sha {
		return 1, fmt.Errorf("origin/%s is %s, expected release candidate %s", branch, fields[0], sha)
	}
	return 0, nil
}

// cmdBuildRegistryServer renders and validates dist/server.json from the tagged server.json template.
func cmdBuildRegistryServer(args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) != 3 {
		return 2, errors.New("usage: release-check build-registry-server vX.Y.Z <dist-dir> <mcp-publisher>")
	}
	version, distDir, publisher := args[0], args[1], args[2]
	mcpbPath := filepath.Join(distDir, "canary-"+version+".mcpb")
	if _, err := os.Stat(mcpbPath); err != nil {
		return 1, fmt.Errorf("missing %s; run make release-mcpb", mcpbPath)
	}
	tmpDir, err := os.MkdirTemp("", "canary-registry-template-*")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(tmpDir)
	tmplPath := filepath.Join(tmpDir, "server.json")
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	if err := materializeTagFile(root, version, "server.json", tmplPath); err != nil {
		return 1, err
	}
	outPath := filepath.Join(distDir, "server.json")
	if code, err := cmdRegistryServer([]string{version, tmplPath, mcpbPath, outPath}, stdout); err != nil {
		return code, err
	}
	return cmdRetryTransport([]string{publisher, "validate", outPath}, stdout, stderr)
}

// cmdPublishGitHubRelease executes the staged draft creation, asset upload, verification, and publication flip.
func cmdPublishGitHubRelease(args []string, stdout io.Writer) (int, error) {
	if len(args) < 2 || len(args) > 3 {
		return 2, errors.New("usage: release-check publish-github-release vX.Y.Z <dist-dir> [title]")
	}
	version, distDir := args[0], args[1]
	title := version
	if len(args) == 3 && strings.TrimSpace(args[2]) != "" {
		title = args[2]
	}
	if !releaseVersionRE.MatchString(version) {
		return 2, fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	if _, err := exec.LookPath("gh"); err != nil {
		return 1, errors.New("gh CLI not on PATH; brew install gh")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	tmpDir, err := os.MkdirTemp("", "canary-release-notes-*")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(tmpDir)

	changelogPath := filepath.Join(tmpDir, "CHANGELOG.md")
	tmplPath := filepath.Join(tmpDir, "release-notes-template.md")
	notesPath := filepath.Join(tmpDir, "notes.md")
	if err := materializeTagFile(root, version, "CHANGELOG.md", changelogPath); err != nil {
		return 1, err
	}
	if err := materializeTagFile(root, version, ".github/release-notes-template.md", tmplPath); err != nil {
		return 1, err
	}
	if code, err := cmdRenderNotes([]string{version, changelogPath, tmplPath, notesPath}); err != nil {
		return code, err
	}

	sumsRaw, err := os.ReadFile(filepath.Join(distDir, "SHA256SUMS"))
	if err != nil {
		return 1, err
	}
	var assets []string
	for _, line := range nonEmptyLines(string(sumsRaw)) {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return 1, fmt.Errorf("malformed SHA256SUMS line: %q", line)
		}
		digest, asset := fields[0], fields[1]
		if digest == "" || asset == "" || strings.Contains(asset, "/") || unsafeAssetRE.MatchString(asset) {
			return 1, fmt.Errorf("unsafe SHA256SUMS asset name: %s", asset)
		}
		full := filepath.Join(distDir, asset)
		if err := checkRegularNonSymlink(full); err != nil {
			return 1, fmt.Errorf("missing checksummed asset %s: %w", asset, err)
		}
		assets = append(assets, full)
	}
	if len(assets) != 10 {
		return 1, fmt.Errorf("expected 10 checksummed payloads, got %d", len(assets))
	}

	var latestBuf bytes.Buffer
	if code, err := cmdLatest([]string{version}, &latestBuf); err != nil {
		return code, err
	}
	latest := strings.TrimSpace(latestBuf.String())
	if code, err := cmdPruneDrafts([]string{version}, stdout); err != nil {
		return code, err
	}
	if code, err := cmdOrigin(nil, stdout); err != nil {
		return code, err
	}
	if code, err := cmdTag([]string{version}, stdout); err != nil {
		return code, err
	}

	if _, err := execCmd(root, "gh", "release", "create", version,
		"--repo", "github.com/osauer/canary", "--verify-tag", "--draft",
		"--notes-file", notesPath, "--title", title); err != nil {
		return 1, err
	}
	uploadArgs := append([]string{version}, assets...)
	uploadArgs = append(uploadArgs,
		filepath.Join(distDir, "SHA256SUMS"),
		filepath.Join(distDir, "SHA256SUMS.asc"),
		filepath.Join(distDir, "SHA256SUMS.ed25519"),
	)
	if code, err := cmdUploadAssets(uploadArgs, stdout); err != nil {
		return code, err
	}
	prevStage, hadStage := os.LookupEnv("CHECK_GITHUB_RELEASE_STAGE")
	_ = os.Setenv("CHECK_GITHUB_RELEASE_STAGE", "draft")
	code, verifyErr := cmdGitHubRelease([]string{version, distDir}, stdout)
	if hadStage {
		_ = os.Setenv("CHECK_GITHUB_RELEASE_STAGE", prevStage)
	} else {
		_ = os.Unsetenv("CHECK_GITHUB_RELEASE_STAGE")
	}
	if verifyErr != nil {
		return code, verifyErr
	}
	if _, err := execCmd(root, "gh", "release", "edit", version,
		"--repo", "github.com/osauer/canary", "--draft=false", "--latest="+latest); err != nil {
		return 1, err
	}
	return 0, nil
}

// cmdPreflightRelease checks all branch, origin, remote-ancestry, and tag-absence preconditions
// before `make release` creates its detached release worktree.
func cmdPreflightRelease(args []string, stdout io.Writer) (int, error) {
	if len(args) != 2 {
		return 2, errors.New("usage: release-check preflight-release vX.Y.Z <main-branch>")
	}
	version, mainBranch := args[0], args[1]
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	if code, err := cmdMajor([]string{version}); err != nil {
		return code, err
	}
	branchOut, err := execCmd(root, "git", "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return 1, fmt.Errorf("checkout must be on %s", mainBranch)
	}
	if branch := strings.TrimSpace(branchOut); branch != mainBranch {
		return 1, fmt.Errorf("%s belongs to %s, not %s", version, mainBranch, branch)
	}
	if code, err := cmdOrigin(nil, stdout); err != nil {
		return code, err
	}
	if _, err := execCmd(root, "git", "fetch", "origin", mainBranch, "--quiet"); err != nil {
		return 1, fmt.Errorf("git fetch origin %s failed; releasing requires the network: %w", mainBranch, err)
	}
	if _, err := execCmd(root, "git", "merge-base", "--is-ancestor", "origin/"+mainBranch, "HEAD"); err != nil {
		ahead, _ := execCmd(root, "git", "log", "--oneline", "HEAD..origin/"+mainBranch)
		return 1, fmt.Errorf("origin/%s has commits this checkout lacks; pull/rebase first:\n%s", mainBranch, strings.TrimSpace(ahead))
	}
	if _, err := execCmd(root, "git", "rev-parse", "--verify", "--quiet", version); err == nil {
		return 1, fmt.Errorf("tag %s already exists locally", version)
	}
	if _, err := execCmd(root, "git", "ls-remote", "--tags", "--exit-code", "origin", version); err == nil {
		return 1, fmt.Errorf("tag %s already exists on origin", version)
	}
	return 0, nil
}

// cmdPreflightResume checks all branch, origin, remote-tag parity, and recovery-controller contract
// preconditions before `make release-resume` creates its controller and immutable tag worktrees.
func cmdPreflightResume(args []string, stdout io.Writer) (int, error) {
	if len(args) != 2 {
		return 2, errors.New("usage: release-check preflight-resume vX.Y.Z <main-branch>")
	}
	version, mainBranch := args[0], args[1]
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	if code, err := cmdMajor([]string{version}); err != nil {
		return code, err
	}
	branchOut, err := execCmd(root, "git", "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return 1, fmt.Errorf("checkout must be on %s", mainBranch)
	}
	if branch := strings.TrimSpace(branchOut); branch != mainBranch {
		return 1, fmt.Errorf("%s belongs to %s, not %s", version, mainBranch, branch)
	}
	if code, err := cmdOrigin(nil, stdout); err != nil {
		return code, err
	}
	if _, err := execCmd(root, "git", "fetch", "origin", "--tags", "--quiet"); err != nil {
		return 1, fmt.Errorf("git fetch origin failed; resuming requires the network: %w", err)
	}
	localTagOut, err := execCmd(root, "git", "rev-parse", "--verify", "--quiet", "refs/tags/"+version+"^{commit}")
	if err != nil {
		return 1, fmt.Errorf("tag %s does not exist locally; nothing to resume — run make release", version)
	}
	releaseSHA := strings.TrimSpace(localTagOut)

	peeledOut, _ := execCmd(root, "git", "ls-remote", "origin", "refs/tags/"+version+"^{}")
	plainOut, _ := execCmd(root, "git", "ls-remote", "origin", "refs/tags/"+version)
	remoteCommit := firstField(peeledOut)
	if remoteCommit == "" {
		remoteCommit = firstField(plainOut)
	}
	if remoteCommit == "" {
		return 1, fmt.Errorf("tag %s is not on origin; the failure predates the irreversible boundary.\n        delete the local tag (git tag -d %s) and re-run make release", version, version)
	}
	if remoteCommit != releaseSHA {
		return 1, fmt.Errorf("origin tag %s points at %s but the local tag at %s; refusing to resume a diverged tag", version, remoteCommit, releaseSHA)
	}
	makefileBlob, err := execCmd(root, "git", "cat-file", "blob", "HEAD^{commit}:Makefile")
	if err != nil || !slices.Contains(strings.Split(makefileBlob, "\n"), "RELEASE_CONTROLLER_CONTRACT = release-controller-v1") {
		return 1, fmt.Errorf("committed HEAD lacks the current recovery-controller contract; update and commit %s first", mainBranch)
	}
	return 0, nil
}

func firstField(s string) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}
