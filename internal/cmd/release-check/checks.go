// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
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
	"time"

	"golang.org/x/mod/semver"
)

var (
	releaseVersionRE   = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.([0-9]+)(-[A-Za-z0-9.-]+)?$`)
	stableVersionRE    = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.([0-9]+)$`)
	moduleMajorRE      = regexp.MustCompile(`/v([0-9]+)$`)
	pluginNameRE       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	unsafeAssetRE      = regexp.MustCompile(`[^A-Za-z0-9._-]`)
	changelogLeakRE    = regexp.MustCompile(`Entries tier by audience|Shape is enforced|lint-enforced|session-internal|No internal finding|make changelog-(lint|stub)`)
	changelogRetiredRE = regexp.MustCompile(`(?i)history\.db|\.jsonl|history\.rotation|rotated/|history index|journal scan`)
	changelogKaCRE     = regexp.MustCompile(`^### (Added|Changed|Deprecated|Removed|Fixed|Security)$`)
	changelogFindingRE = regexp.MustCompile(`(\*\*F-[0-9]+|F#[0-9]+|finding-[0-9]+)`)
	changelogDateRE    = regexp.MustCompile(`^## v[^ ]* — ([0-9]{4}-[0-9]{2}-[0-9]{2}) `)
)

const canonicalChangelogPreamble = "# Changelog\n" +
	"All notable changes to this project are documented here. The project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html), and release entries follow [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) categories (Added / Changed / Deprecated / Removed / Fixed / Security)."

var canonicalReleaseTargets = []string{
	"darwin-arm64",
	"darwin-amd64",
	"linux-amd64",
	"linux-arm64",
}

func execCmd(dir, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg == "" {
			msg = err.Error()
		}
		return out.String(), fmt.Errorf("%s %s: %s", name, strings.Join(args, " "), msg)
	}
	return out.String(), nil
}

func parseVersionMajor(version string) (int, error) {
	m := releaseVersionRE.FindStringSubmatch(version)
	if m == nil {
		return 0, fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	return strconv.Atoi(m[1])
}

func parseModulePath(gomodPath string) (string, error) {
	raw, err := os.ReadFile(gomodPath)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "module" {
			return fields[1], nil
		}
	}
	return "", fmt.Errorf("no module line in %s", gomodPath)
}

func moduleMajor(module string) (int, bool) {
	m := moduleMajorRE.FindStringSubmatch(module)
	if m == nil {
		return 1, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 1, false
	}
	return n, true
}

func repoTopLevel() (string, error) {
	out, err := execCmd("", "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("not inside a git checkout: %w", err)
	}
	return strings.TrimSpace(out), nil
}

func resolveReleaseLine(root, version string) (string, error) {
	vMajor, err := parseVersionMajor(version)
	if err != nil {
		return "", err
	}
	module, err := parseModulePath(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", err
	}
	newest, _ := moduleMajor(module)

	tagsOut, err := execCmd(root, "git", "tag", "--list", "v[0-9]*")
	if err != nil {
		return "", fmt.Errorf("cannot list release tags: %w", err)
	}
	for tag := range strings.SplitSeq(tagsOut, "\n") {
		tag = strings.TrimSpace(tag)
		m := stableVersionRE.FindStringSubmatch(tag)
		if m == nil {
			continue
		}
		if n, err := strconv.Atoi(m[1]); err == nil && n > newest {
			newest = n
		}
	}
	if vMajor > newest {
		return "", fmt.Errorf("%s is above the newest major line v%d; no branch releases it", version, newest)
	}
	if vMajor == newest {
		return "main", nil
	}
	return fmt.Sprintf("release/%d.x", vMajor), nil
}

// cmdLine prints the branch that owns version ("main" or "release/<N>.x").
func cmdLine(args []string, stdout io.Writer) (int, error) {
	if len(args) != 1 {
		return 2, errors.New("usage: release-check line vX.Y.Z")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	branch, err := resolveReleaseLine(root, args[0])
	if err != nil {
		return 1, err
	}
	fmt.Fprintln(stdout, branch)
	return 0, nil
}

// cmdLatest prints "true" if version is at least the highest published stable
// release on GitHub, "false" otherwise (or for any prerelease). Fails closed if
// the published list cannot be read or holds no stable release.
func cmdLatest(args []string, stdout io.Writer) (int, error) {
	if len(args) != 1 {
		return 2, errors.New("usage: release-check latest vX.Y.Z")
	}
	version := args[0]
	if !releaseVersionRE.MatchString(version) {
		return 1, fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	if semver.Prerelease(version) != "" {
		fmt.Fprintln(stdout, "false")
		return 0, nil
	}
	out, err := execCmd("", "gh", "api", "--hostname", "github.com", "--paginate",
		"repos/osauer/canary/releases?per_page=100",
		"--jq", `.[] | [.tag_name, .draft, .prerelease] | @tsv`)
	if err != nil {
		return 1, fmt.Errorf("cannot read the published GitHub release list; refusing to guess the Latest mark: %w", err)
	}
	latest, err := decideLatest(version, out)
	if err != nil {
		return 1, err
	}
	if latest {
		fmt.Fprintln(stdout, "true")
	} else {
		fmt.Fprintln(stdout, "false")
	}
	return 0, nil
}

func decideLatest(version, tsvListing string) (bool, error) {
	if !stableVersionRE.MatchString(version) {
		return false, fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	stable := 0
	newer := false
	for line := range strings.SplitSeq(tsvListing, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) != 3 {
			continue
		}
		tag, draft, prerelease := parts[0], parts[1], parts[2]
		if draft != "false" || prerelease != "false" {
			continue
		}
		if !stableVersionRE.MatchString(tag) {
			continue
		}
		stable++
		if semver.Compare(tag, version) > 0 {
			newer = true
		}
	}
	if stable == 0 {
		return false, errors.New("GitHub lists no published stable release; refusing to guess the Latest mark")
	}
	return !newer, nil
}

// cmdMajor verifies version's major matches go.mod's module path.
func cmdMajor(args []string) (int, error) {
	if len(args) < 1 || len(args) > 2 {
		return 2, errors.New("usage: release-check major vX.Y.Z [go.mod]")
	}
	gomod := "go.mod"
	if len(args) == 2 {
		gomod = args[1]
	}
	if err := checkMajor(args[0], gomod); err != nil {
		return 1, err
	}
	return 0, nil
}

func checkMajor(version, gomod string) error {
	vMajor, err := parseVersionMajor(version)
	if err != nil {
		return err
	}
	module, err := parseModulePath(gomod)
	if err != nil {
		return err
	}
	modMajor, hasSuffix := moduleMajor(module)
	if hasSuffix {
		if vMajor != modMajor {
			return fmt.Errorf("%s is a v%d release, but this tree is module %s (releases v%d versions only)", version, vMajor, module, modMajor)
		}
		return nil
	}
	if vMajor > 1 {
		return fmt.Errorf("%s needs a module path ending in /v%d; this tree is module %s", version, vMajor, module)
	}
	return nil
}

// cmdOrigin checks that git remote "origin" points only to canonical osauer/canary.
func cmdOrigin(args []string, stdout io.Writer) (int, error) {
	dir := ""
	if len(args) == 1 {
		dir = args[0]
	} else if len(args) > 1 {
		return 2, errors.New("usage: release-check origin [repo-root]")
	}
	fetchOut, err := execCmd(dir, "git", "remote", "get-url", "--all", "origin")
	if err != nil {
		return 1, err
	}
	pushOut, _ := execCmd(dir, "git", "remote", "get-url", "--all", "--push", "origin")
	fetchURLs := nonEmptyLines(fetchOut)
	pushURLs := nonEmptyLines(pushOut)
	if len(fetchURLs) != 1 {
		return 1, errors.New("origin must have exactly one fetch URL")
	}
	if len(pushURLs) == 0 {
		pushURLs = fetchURLs
	} else if len(pushURLs) != 1 {
		return 1, errors.New("origin must have at most one explicit push URL")
	}
	if !isCanonicalOrigin(fetchURLs[0]) {
		return 1, errors.New("origin fetch URL is not canonical osauer/canary")
	}
	if !isCanonicalOrigin(pushURLs[0]) {
		return 1, errors.New("origin push URL is not canonical osauer/canary")
	}
	fmt.Fprintln(stdout, "check-release-origin: OK")
	return 0, nil
}

func isCanonicalOrigin(u string) bool {
	u = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(u), "/"), ".git")
	switch u {
	case "https://github.com/osauer/canary",
		"git@github.com:osauer/canary",
		"ssh://git@github.com/osauer/canary":
		return true
	}
	return false
}

func nonEmptyLines(s string) []string {
	var out []string
	for line := range strings.SplitSeq(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// cmdSource verifies clean exact tag or controller checkout for release helpers.
func cmdSource(args []string, stdout io.Writer) (int, error) {
	if len(args) != 3 || args[0] != "--mode" {
		return 2, errors.New("usage: release-check source --mode tag|controller vX.Y.Z")
	}
	mode, version := args[1], args[2]
	if mode != "tag" && mode != "controller" {
		return 2, fmt.Errorf("mode must be tag or controller (got %s)", mode)
	}
	if !releaseVersionRE.MatchString(version) {
		return 1, fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	branch, err := resolveReleaseLine(root, version)
	if err != nil {
		return 1, err
	}
	headOut, err := execCmd(root, "git", "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return 1, fmt.Errorf("cannot resolve HEAD: %w", err)
	}
	tagOut, err := execCmd(root, "git", "rev-parse", "--verify", "refs/tags/"+version+"^{commit}")
	if err != nil {
		return 1, fmt.Errorf("cannot resolve local release tag %s: %w", version, err)
	}
	dirty, err := execCmd(root, "git", "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return 1, err
	}
	if strings.TrimSpace(dirty) != "" {
		return 1, fmt.Errorf("release controller/source is dirty:\n%s", strings.TrimSpace(dirty))
	}
	headSHA := strings.TrimSpace(headOut)
	tagSHA := strings.TrimSpace(tagOut)
	if mode == "tag" {
		if headSHA != tagSHA {
			return 1, fmt.Errorf("HEAD %s is not release tag %s at %s", headSHA, version, tagSHA)
		}
		fmt.Fprintf(stdout, "check-release-source: OK mode=tag tag=%s sha=%s\n", version, headSHA)
		return 0, nil
	}
	controllerRef := "refs/heads/" + branch
	remoteOut, err := execCmd(root, "git", "ls-remote", "--exit-code", "--refs", "origin", controllerRef)
	if err != nil {
		return 1, fmt.Errorf("cannot resolve canonical controller %s: %w", controllerRef, err)
	}
	lines := nonEmptyLines(remoteOut)
	if len(lines) != 1 {
		return 1, errors.New("origin returned malformed controller evidence")
	}
	fields := strings.Fields(lines[0])
	if len(fields) != 2 || fields[1] != controllerRef {
		return 1, errors.New("origin returned malformed controller evidence")
	}
	if headSHA != fields[0] {
		return 1, fmt.Errorf("recovery controller HEAD is not exact origin/%s", branch)
	}
	fmt.Fprintf(stdout, "check-release-source: OK mode=controller branch=%s controller=%s tag=%s tag_sha=%s\n", branch, headSHA, version, tagSHA)
	return 0, nil
}

// cmdTag verifies annotated release or plugin tag locally and on origin.
func cmdTag(args []string, stdout io.Writer) (int, error) {
	mode := "release"
	if len(args) == 2 && (args[0] == "--plugin" || args[0] == "--plugin-local" || args[0] == "--plugin-ref") {
		mode = strings.TrimPrefix(args[0], "--")
		args = args[1:]
	}
	if len(args) != 1 {
		return 2, errors.New("usage: release-check tag [--plugin|--plugin-local|--plugin-ref] vX.Y.Z")
	}
	version := args[0]
	if !releaseVersionRE.MatchString(version) {
		return 1, fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	relOut, err := execCmd("", "git", "rev-parse", "--verify", "refs/tags/"+version+"^{commit}")
	if err != nil {
		return 1, fmt.Errorf("cannot resolve local release tag %s: %w", version, err)
	}
	releaseCommit := strings.TrimSpace(relOut)
	tagName := version
	if mode == "plugin" || mode == "plugin-local" || mode == "plugin-ref" {
		raw, err := execCmd("", "git", "show", "refs/tags/"+version+":claude-plugin/.claude-plugin/plugin.json")
		if err != nil {
			return 1, fmt.Errorf("cannot read plugin manifest from %s: %w", version, err)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			return 1, fmt.Errorf("cannot parse plugin manifest: %w", err)
		}
		name, ok := doc["name"].(string)
		if !ok || !pluginNameRE.MatchString(name) {
			return 1, errors.New("plugin manifest has an unsafe or missing top-level name")
		}
		tagName = name + "--" + version
	}
	if mode == "plugin-ref" {
		fmt.Fprintf(stdout, "refs/tags/%s\n", tagName)
		return 0, nil
	}
	tagRef := "refs/tags/" + tagName
	tagType, err := execCmd("", "git", "cat-file", "-t", tagRef)
	if err != nil || strings.TrimSpace(tagType) != "tag" {
		return 1, fmt.Errorf("%s must be an annotated local tag", tagRef)
	}
	localCommit, err := execCmd("", "git", "rev-parse", "--verify", tagRef+"^{commit}")
	if err != nil {
		return 1, fmt.Errorf("cannot peel local %s: %w", tagRef, err)
	}
	localObject, err := execCmd("", "git", "rev-parse", "--verify", tagRef)
	if err != nil {
		return 1, fmt.Errorf("cannot resolve local %s object: %w", tagRef, err)
	}
	if strings.TrimSpace(localCommit) != releaseCommit {
		return 1, fmt.Errorf("local %s peels to %s, expected %s", tagRef, strings.TrimSpace(localCommit), releaseCommit)
	}
	if mode == "plugin-local" {
		fmt.Fprintf(stdout, "check-release-tag: OK mode=%s tag=%s sha=%s\n", mode, tagName, releaseCommit)
		return 0, nil
	}
	remoteOut, err := execCmd("", "git", "ls-remote", "--exit-code", "origin", tagRef, tagRef+"^{}")
	if err != nil {
		return 1, fmt.Errorf("cannot resolve %s on origin: %w", tagRef, err)
	}
	var remoteObj, remoteCommit string
	var plainCount, peeledCount int
	for _, line := range nonEmptyLines(remoteOut) {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return 1, fmt.Errorf("origin returned malformed tag evidence for %s", tagRef)
		}
		switch fields[1] {
		case tagRef:
			plainCount++
			remoteObj = fields[0]
		case tagRef + "^{}":
			peeledCount++
			remoteCommit = fields[0]
		default:
			return 1, fmt.Errorf("origin returned unexpected ref %s", fields[1])
		}
	}
	if plainCount != 1 || peeledCount != 1 {
		return 1, fmt.Errorf("origin returned malformed or non-annotated tag evidence for %s", tagRef)
	}
	if remoteObj != strings.TrimSpace(localObject) {
		return 1, fmt.Errorf("origin %s object is %s, expected %s", tagRef, remoteObj, strings.TrimSpace(localObject))
	}
	if remoteCommit != releaseCommit {
		return 1, fmt.Errorf("origin %s peels to %s, expected %s", tagRef, remoteCommit, releaseCommit)
	}
	fmt.Fprintf(stdout, "check-release-tag: OK mode=%s tag=%s sha=%s\n", mode, tagName, releaseCommit)
	return 0, nil
}

// cmdSiteSync verifies MCP discovery stamps, bug report placeholder, and
// (for non-patch releases) index.html softwareVersion and llms.txt opening paragraph.
func cmdSiteSync(args []string, stdout io.Writer) (int, error) {
	if len(args) != 1 {
		return 2, errors.New("usage: release-check site-sync vX.Y.Z")
	}
	if err := checkSiteSync(".", args[0], stdout); err != nil {
		return 1, err
	}
	return 0, nil
}

func checkSiteSync(root, version string, stdout io.Writer) error {
	m := releaseVersionRE.FindStringSubmatch(version)
	if m == nil {
		return fmt.Errorf("RELEASE_VERSION must look like vX.Y.Z (got %s)", version)
	}
	major, minor := m[1], m[2]
	patch, _ := strconv.Atoi(m[3])
	plain := strings.TrimPrefix(strings.Split(version, "-")[0], "v")
	if info, err := os.Stat(filepath.Join(root, "site")); err != nil || !info.IsDir() {
		return errors.New("docs/ missing; run from the Canary repo root")
	}
	for _, f := range []struct {
		rel, hint string
	}{
		{"site/mcp-server.json", `bump "version" in site/mcp-server.json — it is the canonical stamp`},
		{"site/.well-known/mcp/server-card.json", `edit "serverInfo"."version" in site/.well-known/mcp/server-card.json by hand`},
	} {
		raw, err := os.ReadFile(filepath.Join(root, f.rel))
		if err != nil || !strings.Contains(string(raw), fmt.Sprintf(`"version": "%s"`, plain)) {
			return fmt.Errorf("%s version is not %s (%s)", f.rel, plain, f.hint)
		}
	}
	tmplPath := filepath.Join(root, ".github/ISSUE_TEMPLATE/bug_report.yml")
	tmpl, err := os.ReadFile(tmplPath)
	if err != nil || !strings.Contains(string(tmpl), fmt.Sprintf(`placeholder: "%s"`, version)) {
		return fmt.Errorf(".github/ISSUE_TEMPLATE/bug_report.yml placeholder is not %s", version)
	}
	if patch != 0 {
		fmt.Fprintf(stdout, "release-site-check: %s is a patch release; MCP discovery and issue-template stamps OK\n", version)
		return nil
	}
	dirty, err := execCmd(root, "git", "status", "--porcelain")
	if err != nil {
		return err
	}
	if strings.TrimSpace(dirty) != "" {
		return fmt.Errorf("working tree is dirty; commit the docs/ website update before releasing %s", version)
	}
	idx, err := os.ReadFile(filepath.Join(root, "site/index.html"))
	if err != nil || !strings.Contains(string(idx), fmt.Sprintf(`"softwareVersion": "%s"`, plain)) {
		return fmt.Errorf("site/index.html softwareVersion is not %s", plain)
	}
	llms, err := os.ReadFile(filepath.Join(root, "site/llms.txt"))
	wantPrefix := fmt.Sprintf("Version %s.%s ", major, minor)
	found := false
	if err == nil {
		for line := range strings.SplitSeq(string(llms), "\n") {
			if strings.HasPrefix(line, wantPrefix) {
				found = true
				break
			}
		}
	}
	if !found {
		return fmt.Errorf("site/llms.txt does not describe version %s.%s", major, minor)
	}
	fmt.Fprintf(stdout, "release-site-check: %s site stamps OK\n", version)
	return nil
}

// cmdPayloadInventory verifies the canonical 10-payload / 13-asset release directory.
func cmdPayloadInventory(args []string, stdout io.Writer) (int, error) {
	if len(args) != 2 {
		return 2, errors.New("usage: release-check payload-inventory vX.Y.Z <abs-dist-dir>")
	}
	version, distDir := args[0], args[1]
	if !releaseVersionRE.MatchString(version) {
		return 2, fmt.Errorf("invalid version: %s", version)
	}
	if !filepath.IsAbs(distDir) {
		return 2, errors.New("dist directory must be absolute")
	}
	if err := checkPayloadInventory(version, distDir); err != nil {
		return 1, err
	}
	fmt.Fprintf(stdout, "check-release-payload-inventory: OK (%s, 10 payloads, 13 published assets)\n", version)
	return 0, nil
}

func checkPayloadInventory(version, distDir string) error {
	linfo, err := os.Lstat(distDir)
	if err != nil || !linfo.IsDir() || linfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is missing or not a directory", distDir)
	}
	expected := make([]string, 0, 10)
	for _, target := range canonicalReleaseTargets {
		expected = append(expected,
			fmt.Sprintf("canary-%s-%s.tar.gz", version, target),
			fmt.Sprintf("canary-trading-%s-%s.tar.gz", version, target),
		)
	}
	expected = append(expected, fmt.Sprintf("canary-%s.mcpb", version), "canary.mcpb")
	slices.Sort(expected)

	entries, err := os.ReadDir(distDir)
	if err != nil {
		return err
	}
	var actual []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".tar.gz") && !strings.HasSuffix(name, ".mcpb") {
			continue
		}
		info, err := os.Lstat(filepath.Join(distDir, name))
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink", filepath.Join(distDir, name))
		}
		if info.Mode().IsRegular() {
			actual = append(actual, name)
		}
	}
	slices.Sort(actual)
	if !slices.Equal(actual, expected) {
		return fmt.Errorf("published payload inventory differs from canonical matrix: got %v, want %v", actual, expected)
	}
	for _, asset := range expected {
		if asset == "" || strings.HasPrefix(asset, ".") || unsafeAssetRE.MatchString(asset) {
			return fmt.Errorf("unsafe payload name: %s", asset)
		}
		info, err := os.Lstat(filepath.Join(distDir, asset))
		if err != nil || info.Mode()&os.ModeSymlink != 0 || info.Size() == 0 {
			return fmt.Errorf("%s is missing, symlink, or empty", filepath.Join(distDir, asset))
		}
	}
	for _, signed := range []string{"SHA256SUMS", "SHA256SUMS.asc", "SHA256SUMS.ed25519"} {
		p := filepath.Join(distDir, signed)
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("%s missing, symlink, or empty", p)
		}
	}
	sumRaw, err := os.ReadFile(filepath.Join(distDir, "SHA256SUMS"))
	if err != nil {
		return err
	}
	var checksummed []string
	for _, line := range nonEmptyLines(string(sumRaw)) {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return fmt.Errorf("malformed SHA256SUMS line: %q", line)
		}
		checksummed = append(checksummed, fields[len(fields)-1])
	}
	if len(checksummed) != 10 {
		return fmt.Errorf("expected 10 checksummed payloads, got %d", len(checksummed))
	}
	slices.Sort(checksummed)
	if !slices.Equal(checksummed, expected) {
		return fmt.Errorf("SHA256SUMS does not cover exact canonical payloads: got %v, want %v", checksummed, expected)
	}
	return nil
}

// cmdChangelogPublic verifies CHANGELOG.md has no non-public preamble or template leaks.
func cmdChangelogPublic(args []string, stdout io.Writer) (int, error) {
	path := "CHANGELOG.md"
	if len(args) == 1 {
		path = args[0]
	} else if len(args) > 1 {
		return 2, errors.New("usage: release-check changelog-public [CHANGELOG.md]")
	}
	if err := checkChangelogPublic(path); err != nil {
		return 1, err
	}
	fmt.Fprintln(stdout, "check-changelog-public: OK")
	return 0, nil
}

func checkChangelogPublic(path string) error {
	return checkChangelogPublicWithCap(path, true)
}

func checkChangelogPublicWithCap(path string, checkSizeCap bool) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("changelog is missing or unsafe: %s", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(string(raw), "\n")
	var preamble []string
	for _, line := range lines {
		if line == "## Unreleased" || (strings.HasPrefix(line, "## v") && len(line) > 4 && line[4] >= '0' && line[4] <= '9') {
			break
		}
		if strings.TrimSpace(line) != "" {
			preamble = append(preamble, line)
		}
	}
	if strings.Join(preamble, "\n") != canonicalChangelogPreamble {
		return fmt.Errorf("%s preamble contains non-public or unexpected prose", path)
	}
	for i, line := range lines {
		if strings.Contains(line, "<!--") {
			return fmt.Errorf("%s:%d contains HTML comment", path, i+1)
		}
		if changelogLeakRE.MatchString(line) {
			return fmt.Errorf("%s:%d contains maintainer-process wording", path, i+1)
		}
	}
	return checkChangelogAntiDrift(raw, checkSizeCap)
}

// cmdChangelogEntry validates the topmost CHANGELOG entry for a release.
func cmdChangelogEntry(args []string, stdout io.Writer) (int, error) {
	historical := false
	path := "CHANGELOG.md"
	var version string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--historical":
			historical = true
		case "--path":
			if i+1 >= len(args) {
				return 2, errors.New("--path requires a value")
			}
			i++
			path = args[i]
		default:
			if version != "" {
				return 2, errors.New("usage: release-check changelog-entry [--historical] [--path CHANGELOG.md] vX.Y.Z")
			}
			version = args[i]
		}
	}
	if version == "" {
		return 2, errors.New("usage: release-check changelog-entry [--historical] [--path CHANGELOG.md] vX.Y.Z")
	}
	if err := checkChangelogEntry(path, version, historical, time.Now().Format("2006-01-02")); err != nil {
		return 1, err
	}
	fmt.Fprintf(stdout, "check-changelog-entry: %s OK\n", version)
	return 0, nil
}

func checkChangelogEntry(path, ver string, historical bool, today string) error {
	if err := checkChangelogPublicWithCap(path, !historical); err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(string(raw), "\n")
	topIdx := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "## ") {
			topIdx = i
			break
		}
	}
	if topIdx < 0 {
		return fmt.Errorf("%s has no '## v' entries", path)
	}
	head := lines[topIdx]
	if !strings.HasPrefix(head, "## "+ver+" — ") {
		return fmt.Errorf("topmost CHANGELOG entry is %q, expected '## %s — <YYYY-MM-DD HH:MM TZ>'", head, ver)
	}
	if !historical {
		m := changelogDateRE.FindStringSubmatch(head)
		if m == nil || m[1] != today {
			got := ""
			if m != nil {
				got = m[1]
			}
			return fmt.Errorf("%s heading date is %q; release date is %s", ver, got, today)
		}
	}
	endIdx := len(lines)
	for i := topIdx + 1; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "## v") && len(lines[i]) > 4 && lines[i][4] >= '0' && lines[i][4] <= '9' {
			endIdx = i
			break
		}
	}
	entry := lines[topIdx:endIdx]

	seenHeading := map[string]bool{}
	inNew, hasNewContent, hasPatchReason := false, false, false
	hasKaC, inKaC := false, false
	inEng, engLines := false, 0

	for offset, line := range entry {
		if changelogRetiredRE.MatchString(line) {
			return fmt.Errorf("%s still describes retired history-file architecture", ver)
		}
		if strings.HasPrefix(line, "### ") {
			if !historical && seenHeading[line] {
				return fmt.Errorf("%s has %q more than once", ver, line)
			}
			seenHeading[line] = true
			inNew = line == "### What's new"
			inKaC = changelogKaCRE.MatchString(line)
			if inKaC {
				hasKaC = true
			}
			inEng = line == "### Engineering notes"
			continue
		}
		if inNew && strings.TrimSpace(line) != "" {
			hasNewContent = true
			hasPatchReason = hasPatchReason || patchReasonRE.MatchString(line)
		}
		if inEng {
			engLines++
		}
		if inKaC && changelogFindingRE.MatchString(line) {
			return fmt.Errorf("%s KaC bullet L%d references an internal finding ID", ver, topIdx+offset+1)
		}
	}
	if !hasNewContent {
		return fmt.Errorf("%s has no non-empty '### What's new' section", ver)
	}
	if !historical && semver.Prerelease(ver) == "" && isPatchRelease(ver) && !hasPatchReason {
		return fmt.Errorf("%s is a patch and does not say why it could not wait; add this bullet under '### What's new': \"%s<reason>.\" with <reason> one of: %s", ver, patchReasonLead, patchReasons)
	}
	if !hasKaC {
		return fmt.Errorf("%s has no ### Added/Changed/Deprecated/Removed/Fixed/Security section", ver)
	}
	if engLines > 15 {
		return fmt.Errorf("%s '### Engineering notes' has %d lines (limit 15)", ver, engLines)
	}
	return nil
}

// cmdGitHubState prints "existing" (HTTP 200) or "absent" (HTTP 404) for a release tag.
func cmdGitHubState(args []string, stdout io.Writer) (int, error) {
	if len(args) != 1 {
		return 2, errors.New("usage: release-check github-state vX.Y.Z")
	}
	version := args[0]
	if !releaseVersionRE.MatchString(version) {
		return 2, fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	out, runErr := execCmd("", "gh", "api", "--hostname", "github.com", "--include", "-X", "GET",
		"repos/osauer/canary/releases/tags/"+version)
	state, err := parseGitHubReleaseState(out, runErr == nil)
	if err != nil {
		return 1, err
	}
	fmt.Fprintln(stdout, state)
	return 0, nil
}

func parseGitHubReleaseState(raw string, ok bool) (string, error) {
	var httpLines []string
	var firstLine string
	for i, line := range strings.Split(raw, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if i == 0 {
			firstLine = line
		}
		if strings.HasPrefix(line, "HTTP/") {
			httpLines = append(httpLines, line)
		}
	}
	if len(httpLines) != 1 || firstLine != httpLines[0] {
		return "", errors.New("GitHub response did not contain one strict leading HTTP status")
	}
	switch {
	case ok && (strings.HasPrefix(firstLine, "HTTP/1.1 200 ") || strings.HasPrefix(firstLine, "HTTP/2.0 200 ")):
		return "existing", nil
	case !ok && (strings.HasPrefix(firstLine, "HTTP/1.1 404 ") || strings.HasPrefix(firstLine, "HTTP/2.0 404 ")):
		return "absent", nil
	default:
		return "", fmt.Errorf("GitHub release state is unavailable or ambiguous (%s)", firstLine)
	}
}

// cmdPruneDrafts deletes leftover GitHub draft releases for version.
func cmdPruneDrafts(args []string, stdout io.Writer) (int, error) {
	if len(args) != 1 {
		return 2, errors.New("usage: release-check prune-drafts vX.Y.Z")
	}
	version := args[0]
	if !releaseVersionRE.MatchString(version) {
		return 2, fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	out, err := execCmd("", "gh", "api", "--hostname", "github.com", "--paginate",
		"repos/osauer/canary/releases?per_page=100",
		"--jq", fmt.Sprintf(`.[] | select(.draft == true and .tag_name == %q) | .id`, version))
	if err != nil {
		return 1, err
	}
	for _, id := range nonEmptyLines(out) {
		if _, err := strconv.ParseInt(id, 10, 64); err != nil {
			return 1, fmt.Errorf("unexpected draft id: %s", id)
		}
		fmt.Fprintf(stdout, "prune-github-release-drafts: deleting stale draft %s for %s\n", id, version)
		if _, err := execCmd("", "gh", "api", "--hostname", "github.com", "-X", "DELETE", "repos/osauer/canary/releases/"+id); err != nil {
			return 1, err
		}
	}
	return 0, nil
}
