// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

const (
	registryServerName        = "io.github.osauer/canary"
	registryBaseURL           = "https://registry.modelcontextprotocol.io/v0.1/servers/io.github.osauer%2Fcanary/versions/"
	maxRegistryDescriptionLen = 100
	registryPollInterval      = 15 * time.Second
	registryPollWait          = 420 * time.Second
)

var (
	plainSemverRE      = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.-]+)?$`)
	publishedAlreadyRE = regexp.MustCompile(`(?i)already exists|already published|duplicate|version .+ exists|conflict|(^|[^0-9])409([^0-9]|$)`)
	authExpiredRE      = regexp.MustCompile(`(?i)unauthorized|not logged in|login|jwt|token.*expired|expired.*token|invalid.*token|token.*invalid`)
	formulaVersionRE   = regexp.MustCompile(`(?m)^[ \t]*version "([0-9]+\.[0-9]+\.[0-9]+)"[ \t]*$`)
	majorUpdateGuideRE = regexp.MustCompile(`(?m)^const majorUpdateGuideURL = "(https:[^"]*)"$`)
	tradingBuildTagRE  = regexp.MustCompile(`build[ \t]+-tags=.*trading`)
	canonicalRepoID    = "1234071553"
	registryHTTPClient = &http.Client{Timeout: 10 * time.Second}
)

type registryServerDoc struct {
	Schema      string             `json:"$schema,omitempty"`
	Name        string             `json:"name"`
	Title       string             `json:"title,omitempty"`
	Description string             `json:"description"`
	Version     string             `json:"version"`
	WebsiteURL  string             `json:"websiteUrl,omitempty"`
	Repository  registryRepository `json:"repository"`
	Packages    []registryPackage  `json:"packages"`
}

type registryRepository struct {
	URL    string `json:"url"`
	Source string `json:"source"`
	ID     string `json:"id,omitempty"`
}

type registryPackage struct {
	RegistryType string            `json:"registryType"`
	Identifier   string            `json:"identifier"`
	FileSHA256   string            `json:"fileSha256"`
	Transport    registryTransport `json:"transport"`
}

type registryTransport struct {
	Type string `json:"type"`
}

// --- registry-server ---

func cmdRegistryServer(args []string, stdout io.Writer) (int, error) {
	if len(args) != 4 {
		return 2, errors.New("usage: release-check registry-server vX.Y.Z release-server.json dist/canary-vX.Y.Z.mcpb dist/server.json")
	}
	releaseVersion, templatePath, mcpbPath, outputPath := args[0], args[1], args[2], args[3]
	if !releaseVersionRE.MatchString(releaseVersion) {
		return 1, fmt.Errorf("RELEASE_VERSION must look like vX.Y.Z (got %q)", releaseVersion)
	}
	if err := checkRegularNonSymlink(templatePath); err != nil {
		return 1, fmt.Errorf("release server template %w", err)
	}
	if err := checkRegularNonSymlink(mcpbPath); err != nil {
		return 1, fmt.Errorf("release MCPB %w", err)
	}
	data, err := os.ReadFile(templatePath)
	if err != nil {
		return 1, err
	}
	var server registryServerDoc
	if err := json.Unmarshal(data, &server); err != nil {
		return 1, fmt.Errorf("read release server template: %w", err)
	}
	if server.Name == "" || server.Description == "" {
		return 1, errors.New("release server template must define name and description")
	}
	if len(server.Description) > maxRegistryDescriptionLen {
		return 1, fmt.Errorf("release server template description must be <= %d characters for MCP Registry (got %d)", maxRegistryDescriptionLen, len(server.Description))
	}
	server.Version = strings.TrimPrefix(releaseVersion, "v")
	digest, err := sha256File(mcpbPath)
	if err != nil {
		return 1, err
	}
	server.Packages = []registryPackage{{
		RegistryType: "mcpb",
		Identifier:   fmt.Sprintf("https://github.com/%s/releases/download/%s/canary-%s.mcpb", canaryRepoSlug, releaseVersion, releaseVersion),
		FileSHA256:   digest,
		Transport:    registryTransport{Type: "stdio"},
	}}
	out, err := json.MarshalIndent(server, "", "  ")
	if err != nil {
		return 1, err
	}
	out = append(out, '\n')
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
		return 1, err
	}
	if err := atomicWriteRegular(outputPath, out, 0o644); err != nil {
		return 1, err
	}
	fmt.Fprintf(stdout, "release-registry-server: wrote %s for %s (%s)\n", outputPath, releaseVersion, digest)
	return 0, nil
}

// --- shared MCP Registry validation & polling ---

func loadAndVerifyServerJSON(serverPath, requiredVersion string) (string, map[string]any, []byte, error) {
	if err := checkRegularNonSymlink(serverPath); err != nil {
		return "", nil, nil, fmt.Errorf("expected server JSON %w", err)
	}
	raw, err := os.ReadFile(serverPath)
	if err != nil {
		return "", nil, nil, err
	}
	payload, err := decodeStrictJSONObject(raw)
	if err != nil {
		return "", nil, nil, fmt.Errorf("server JSON is unreadable: %w", err)
	}
	if name, _ := payload["name"].(string); name != registryServerName {
		return "", nil, nil, fmt.Errorf("server JSON name must be exactly %s", registryServerName)
	}
	ver, _ := payload["version"].(string)
	if !plainSemverRE.MatchString(ver) {
		return "", nil, nil, errors.New("server JSON version must look like X.Y.Z")
	}
	if requiredVersion != "" && ver != requiredVersion {
		return "", nil, nil, errors.New("server JSON version does not match the release")
	}
	wantRepo := map[string]any{
		"url":    "https://github.com/" + canaryRepoSlug,
		"source": "github",
		"id":     canonicalRepoID,
	}
	if !reflect.DeepEqual(payload["repository"], wantRepo) {
		return "", nil, nil, errors.New("server JSON repository identity is not canonical")
	}
	pkgs, ok := payload["packages"].([]any)
	if !ok || len(pkgs) != 1 {
		return "", nil, nil, errors.New("server JSON must contain exactly one package")
	}
	pkg, ok := pkgs[0].(map[string]any)
	if !ok || len(pkg) != 4 {
		return "", nil, nil, errors.New("server JSON package fields are not exact")
	}
	if pkg["registryType"] != "mcpb" {
		return "", nil, nil, errors.New("server JSON package registryType must be mcpb")
	}
	if !reflect.DeepEqual(pkg["transport"], map[string]any{"type": "stdio"}) {
		return "", nil, nil, errors.New("server JSON package transport must be exact stdio")
	}
	wantID := fmt.Sprintf("https://github.com/%s/releases/download/v%s/canary-v%s.mcpb", canaryRepoSlug, ver, ver)
	if pkg["identifier"] != wantID {
		return "", nil, nil, errors.New("server JSON package identifier is not canonical")
	}
	mcpbPath := filepath.Join(filepath.Dir(serverPath), fmt.Sprintf("canary-v%s.mcpb", ver))
	if err := checkRegularNonSymlink(mcpbPath); err != nil {
		return "", nil, nil, fmt.Errorf("verified MCPB %w", err)
	}
	digest, err := sha256File(mcpbPath)
	if err != nil {
		return "", nil, nil, err
	}
	if pkg["fileSha256"] != digest {
		return "", nil, nil, errors.New("server JSON fileSha256 does not match the verified MCPB")
	}
	snapshot, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", nil, nil, err
	}
	snapshot = append(snapshot, '\n')
	return ver, payload, snapshot, nil
}

func decodeStrictJSONObject(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("trailing JSON content")
	}
	obj, ok := val.(map[string]any)
	if !ok {
		return nil, errors.New("JSON value must be an object")
	}
	return obj, nil
}

func queryExactRegistryOnce(client *http.Client, url string, expected map[string]any) (string, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(3 * time.Second)
		}
		resp, err := client.Get(url)
		if err != nil {
			lastErr = err
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return "unavailable", fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		obj, err := decodeStrictJSONObject(body)
		if err != nil {
			return "malformed", err
		}
		server, ok := obj["server"].(map[string]any)
		if !ok {
			return "malformed", errors.New("registry response lacks typed server object")
		}
		if !reflect.DeepEqual(server, expected) {
			return "malformed", errors.New("registry server does not match verified expected metadata")
		}
		return "exact", nil
	}
	return "unavailable", lastErr
}

// --- registry-verify-first ---

func cmdRegistryVerifyFirst(args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) < 3 {
		return 2, errors.New("usage: release-check registry-verify-first vX.Y.Z expected-server.json fallback-cmd [args...]")
	}
	releaseVersion, serverPath, fallback := args[0], args[1], args[2:]
	if !releaseVersionRE.MatchString(releaseVersion) {
		return 2, fmt.Errorf("release version must look like vX.Y.Z (got %s)", releaseVersion)
	}
	wantVer := strings.TrimPrefix(releaseVersion, "v")
	ver, expected, _, err := loadAndVerifyServerJSON(serverPath, wantVer)
	if err != nil {
		return 1, err
	}
	url := registryBaseURL + ver
	maxAttempts := int(registryPollWait/registryPollInterval) + 1
	deadline := time.Now().Add(registryPollWait)
	haveGH := false
	if _, err := exec.LookPath("gh"); err == nil {
		haveGH = true
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		state, qErr := queryExactRegistryOnce(registryHTTPClient, url, expected)
		if state == "exact" {
			fmt.Fprintf(stdout, "registry-publish: Actions OIDC workflow published exact version %s; registry verification succeeded without local login.\n", ver)
			return 0, nil
		}
		if state == "malformed" {
			fmt.Fprintf(stdout, "registry-publish: poll %d/%d: exact registry record was malformed or mismatched; retrying\n", attempt, maxAttempts)
		} else {
			fmt.Fprintf(stdout, "registry-publish: poll %d/%d: registry query failed: %v; retrying\n", attempt, maxAttempts, qErr)
		}
		if haveGH && (attempt-1)%4 == 0 {
			if status, ok := actionsWorkflowStatus(releaseVersion); ok {
				fmt.Fprintf(stdout, "registry-publish: Actions registry-publish for %s: %s\n", releaseVersion, status)
			}
		}
		if attempt >= maxAttempts || !time.Now().Before(deadline) {
			break
		}
		delay := min(registryPollInterval, time.Until(deadline))
		if delay > 0 {
			time.Sleep(delay)
		}
	}

	fmt.Fprintf(stderr, "\nregistry-publish: OIDC WORKFLOW DID NOT DELIVER %s; FALLING BACK TO LOCAL PUBLISH.\n\n", releaseVersion)
	cmd := exec.Command(fallback[0], fallback[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), err
		}
		return 1, err
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		state, qErr := queryExactRegistryOnce(registryHTTPClient, url, expected)
		if state == "exact" {
			fmt.Fprintf(stdout, "registry-publish: local fallback published exact version %s; post-publish registry verification succeeded.\n", ver)
			return 0, nil
		}
		fmt.Fprintf(stderr, "registry-publish: post-publish poll %d/%d: %s (%v)\n", attempt, maxAttempts, state, qErr)
		if attempt < maxAttempts {
			time.Sleep(registryPollInterval)
		}
	}
	return 1, fmt.Errorf("fallback returned success but exact %s@%s is not verifiable", registryServerName, ver)
}

func actionsWorkflowStatus(releaseVersion string) (string, bool) {
	out, err := execCmd("", "gh", "run", "list", "--workflow", "registry-publish.yml", "--branch", releaseVersion, "--limit", "1", "--json", "status,conclusion,url")
	if err != nil {
		return "", false
	}
	var runs []struct {
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		URL        string `json:"url"`
	}
	if err := json.Unmarshal([]byte(out), &runs); err != nil || len(runs) == 0 {
		return "", false
	}
	conc := runs[0].Conclusion
	if conc == "" {
		conc = "pending"
	}
	return strings.TrimSpace(fmt.Sprintf("%s/%s %s", runs[0].Status, conc, runs[0].URL)), true
}

// --- registry-publish ---

func cmdRegistryPublish(args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) != 2 {
		return 2, errors.New("usage: release-check registry-publish <mcp-publisher> <server.json>")
	}
	publisher, serverPath := args[0], args[1]
	autoLogin := os.Getenv("MCP_REGISTRY_AUTO_LOGIN")
	if autoLogin == "" {
		autoLogin = "1"
	}
	loginMethod := os.Getenv("MCP_REGISTRY_LOGIN_METHOD")
	if loginMethod == "" {
		loginMethod = "github"
	}
	ver, expected, snapshot, err := loadAndVerifyServerJSON(serverPath, "")
	if err != nil {
		return 1, err
	}
	work, err := os.MkdirTemp("", "canary-registry-publish.*")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(work)
	snapPath := filepath.Join(work, "server.json")
	if err := os.WriteFile(snapPath, snapshot, 0o644); err != nil {
		return 1, err
	}

	url := registryBaseURL + ver
	maxAttempts := int(registryPollWait/registryPollInterval) + 1
	verifyPublished := func() error {
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			state, qErr := queryExactRegistryOnce(registryHTTPClient, url, expected)
			if state == "exact" {
				fmt.Fprintf(stdout, "registry-publish: registry verified exact %s@%s\n", registryServerName, ver)
				return nil
			}
			if attempt < maxAttempts {
				time.Sleep(registryPollInterval)
			} else {
				return fmt.Errorf("exact post-publish registry verification failed (%s: %v)", state, qErr)
			}
		}
		return errors.New("exact post-publish registry verification failed")
	}

	runPublish := func() (string, int, error) {
		cmd := exec.Command(publisher, "publish", snapPath)
		var buf bytes.Buffer
		cmd.Stdout = &buf
		cmd.Stderr = &buf
		err := cmd.Run()
		code := 0
		if err != nil {
			code = 1
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				code = exitErr.ExitCode()
			}
		}
		return buf.String(), code, err
	}

	out, code, err := runPublish()
	if err == nil {
		fmt.Fprint(stdout, out)
		if vErr := verifyPublished(); vErr != nil {
			return 1, vErr
		}
		return 0, nil
	}
	fmt.Fprint(stderr, out)
	if publishedAlreadyRE.MatchString(out) {
		fmt.Fprintln(stderr, "registry-publish: publisher reported a possible existing version; requiring typed registry proof.")
		if vErr := verifyPublished(); vErr == nil {
			return 0, nil
		}
	}
	if autoLogin != "1" || !authExpiredRE.MatchString(out) {
		return code, err
	}
	fmt.Fprintf(stderr, "\nregistry-publish: MCP Registry auth appears expired; starting '%s login %s'.\n\n", filepath.Base(publisher), loginMethod)
	loginCmd := exec.Command(publisher, "login", loginMethod)
	loginCmd.Stdin = os.Stdin
	loginCmd.Stdout = stdout
	loginCmd.Stderr = stderr
	if lErr := loginCmd.Run(); lErr != nil {
		return 1, lErr
	}
	out, code, err = runPublish()
	if err == nil {
		fmt.Fprint(stdout, out)
		if vErr := verifyPublished(); vErr != nil {
			return 1, vErr
		}
		return 0, nil
	}
	fmt.Fprint(stderr, out)
	if publishedAlreadyRE.MatchString(out) {
		fmt.Fprintln(stderr, "registry-publish: publisher reported a possible existing version after login; requiring typed registry proof.")
		if vErr := verifyPublished(); vErr == nil {
			return 0, nil
		}
	}
	return code, err
}

// --- homebrew-tap ---

func cmdHomebrewTap(args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("homebrew-tap", flag.ContinueOnError)
	dryRun := fs.Bool("dry-run", false, "print rendered formula without cloning or pushing")
	skipIfOlder := fs.Bool("skip-if-older", false, "skip prereleases and versions older than the current formula")
	tapRepo := fs.String("tap-repo", "osauer/homebrew-tap", "GitHub tap repository")
	tapRemote := fs.String("tap-remote", "", "explicit git remote URL for the tap")
	sumsFile := fs.String("sums-file", "", "local SHA256SUMS file instead of downloading from GitHub")
	if err := fs.Parse(args); err != nil {
		return 2, err
	}
	if fs.NArg() != 1 {
		return 2, errors.New("usage: release-check homebrew-tap [--dry-run] [--skip-if-older] [--tap-repo O/R] [--tap-remote URL] [--sums-file PATH] vX.Y.Z")
	}
	tag := fs.Arg(0)
	if releaseVersionRE.MatchString(tag) && !stableVersionRE.MatchString(tag) {
		if *skipIfOlder {
			fmt.Fprintf(stdout, "update-homebrew-tap: skipping prerelease %s\n", tag)
			return 0, nil
		}
		return 1, fmt.Errorf("stable release tag vX.Y.Z required (got %q)", tag)
	}
	if !stableVersionRE.MatchString(tag) {
		return 1, fmt.Errorf("stable release tag vX.Y.Z required (got %q)", tag)
	}
	version := strings.TrimPrefix(tag, "v")

	work, err := os.MkdirTemp("", "canary-homebrew-tap.*")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(work)

	sumsPath := filepath.Join(work, "SHA256SUMS")
	if *sumsFile != "" {
		raw, err := os.ReadFile(*sumsFile)
		if err != nil {
			return 1, err
		}
		if err := os.WriteFile(sumsPath, raw, 0o644); err != nil {
			return 1, err
		}
	} else {
		if _, err := execCmd("", "gh", "release", "download", tag, "--repo", canaryRepoSlug, "--pattern", "SHA256SUMS", "--dir", work); err != nil {
			return 1, err
		}
	}
	sumsRaw, err := os.ReadFile(sumsPath)
	if err != nil {
		return 1, err
	}
	formula, err := renderHomebrewFormula(tag, string(sumsRaw))
	if err != nil {
		return 1, err
	}
	formulaPath := filepath.Join(work, "canary.rb")
	if err := os.WriteFile(formulaPath, []byte(formula), 0o644); err != nil {
		return 1, err
	}
	if _, err := exec.LookPath("ruby"); err == nil {
		if _, err := execCmd("", "ruby", "-c", formulaPath); err != nil {
			return 1, fmt.Errorf("ruby syntax check failed: %w", err)
		}
	}
	if *dryRun {
		fmt.Fprint(stdout, formula)
		return 0, nil
	}
	tapDir := filepath.Join(work, "tap")
	if *tapRemote != "" {
		if _, err := execCmd("", "git", "clone", "--depth", "1", "--quiet", *tapRemote, tapDir); err != nil {
			return 1, err
		}
	} else {
		if _, err := execCmd("", "gh", "repo", "clone", *tapRepo, tapDir, "--", "--depth", "1"); err != nil {
			return 1, err
		}
	}
	destPath := filepath.Join(tapDir, "Formula", "canary.rb")
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return 1, err
	}
	if existing, err := os.ReadFile(destPath); err == nil {
		if m := formulaVersionRE.FindSubmatch(existing); m != nil {
			cur := string(m[1])
			if semver.Compare("v"+version, "v"+cur) < 0 {
				if *skipIfOlder {
					fmt.Fprintf(stdout, "update-homebrew-tap: %s Formula/canary.rb is already at newer v%s; skipping %s\n", *tapRepo, cur, tag)
					return 0, nil
				}
				return 1, fmt.Errorf("refusing to downgrade %s Formula/canary.rb from v%s to %s", *tapRepo, cur, tag)
			}
		}
		if string(existing) == formula {
			fmt.Fprintf(stdout, "update-homebrew-tap: %s Formula/canary.rb is already at %s\n", *tapRepo, tag)
			return 0, nil
		}
	}
	if err := os.WriteFile(destPath, []byte(formula), 0o644); err != nil {
		return 1, err
	}
	if _, err := execCmd(tapDir, "git", "add", "Formula/canary.rb"); err != nil {
		return 1, err
	}
	if _, err := execCmd(tapDir, "git", "commit", "-m", "Bump canary to "+tag); err != nil {
		return 1, err
	}
	if _, err := execCmd(tapDir, "git", "push", "origin", "HEAD:main"); err != nil {
		return 1, err
	}
	fmt.Fprintf(stdout, "update-homebrew-tap: updated %s Formula/canary.rb to %s\n", *tapRepo, tag)
	return 0, nil
}

func renderHomebrewFormula(tag, sumsText string) (string, error) {
	entries := map[string]string{}
	for line := range strings.SplitSeq(sumsText, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && sha256HexRE.MatchString(fields[0]) {
			entries[strings.TrimPrefix(fields[1], "*")] = fields[0]
		}
	}
	shaFor := func(target string) (string, error) {
		asset := fmt.Sprintf("canary-%s-%s.tar.gz", tag, target)
		sha, ok := entries[asset]
		if !ok {
			return "", fmt.Errorf("missing or invalid SHA-256 for %s in SHA256SUMS", asset)
		}
		return sha, nil
	}
	darwinArm, err := shaFor("darwin-arm64")
	if err != nil {
		return "", err
	}
	darwinAmd, err := shaFor("darwin-amd64")
	if err != nil {
		return "", err
	}
	linuxArm, err := shaFor("linux-arm64")
	if err != nil {
		return "", err
	}
	linuxAmd, err := shaFor("linux-amd64")
	if err != nil {
		return "", err
	}
	version := strings.TrimPrefix(tag, "v")
	return fmt.Sprintf(`class Canary < Formula
  desc "Local Interactive Brokers (IBKR) MCP server, risk-desk CLI and daemon"
  homepage "https://osauer.dev/canary/"
  version "%s"
  license "MIT"

  on_macos do
    if Hardware::CPU.arm?
      url "https://github.com/osauer/canary/releases/download/v#{version}/canary-v#{version}-darwin-arm64.tar.gz"
      sha256 "%s"
    else
      url "https://github.com/osauer/canary/releases/download/v#{version}/canary-v#{version}-darwin-amd64.tar.gz"
      sha256 "%s"
    end
  end

  on_linux do
    if Hardware::CPU.arm?
      url "https://github.com/osauer/canary/releases/download/v#{version}/canary-v#{version}-linux-arm64.tar.gz"
      sha256 "%s"
    else
      url "https://github.com/osauer/canary/releases/download/v#{version}/canary-v#{version}-linux-amd64.tar.gz"
      sha256 "%s"
    end
  end

  def install
    bin.install "canary"
  end

  def caveats
    <<~EOS
      This formula installs the standard Canary binary (never canary-trading).
      Requires IB Gateway 10.37+ or TWS running locally with API socket access enabled.

      Quick start:
        canary status
        canary brief
    EOS
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/canary version")
  end
end
`, version, darwinArm, darwinAmd, linuxArm, linuxAmd), nil
}

// --- public-self-update ---

type publicReleaseSummary struct {
	TagName    string `json:"tag_name"`
	Draft      *bool  `json:"draft"`
	Prerelease *bool  `json:"prerelease"`
}

func selectPriorPublicRelease(target string, rawPages string) (string, string, error) {
	if !stableVersionRE.MatchString(target) {
		return "", "", fmt.Errorf("version must be a stable vX.Y.Z release (got %s)", target)
	}
	dec := json.NewDecoder(strings.NewReader(rawPages))
	stable := map[string]bool{}
	for {
		var page []publicReleaseSummary
		if err := dec.Decode(&page); err == io.EOF {
			break
		} else if err != nil {
			return "", "", fmt.Errorf("malformed GitHub release list: %w", err)
		}
		for _, r := range page {
			if r.Draft == nil || *r.Draft || r.Prerelease == nil || *r.Prerelease {
				continue
			}
			if stableVersionRE.MatchString(r.TagName) {
				stable[r.TagName] = true
			}
		}
	}
	if !stable[target] {
		return "", "", fmt.Errorf("%s is not a published stable release", target)
	}
	targetMajor := semver.Major(target)
	bestSame, bestEarlier := "", ""
	for tag := range stable {
		if semver.Compare(tag, target) >= 0 {
			continue
		}
		if semver.Major(tag) == targetMajor {
			if bestSame == "" || semver.Compare(tag, bestSame) > 0 {
				bestSame = tag
			}
		} else if semver.Compare(semver.Major(tag)+".0.0", targetMajor+".0.0") < 0 {
			if bestEarlier == "" || semver.Compare(tag, bestEarlier) > 0 {
				bestEarlier = tag
			}
		}
	}
	if bestSame != "" {
		return bestSame, "same-major", nil
	}
	if bestEarlier != "" {
		return bestEarlier, "earlier-major", nil
	}
	return "", "", fmt.Errorf("no stable release before %s is published", target)
}

func cmdPublicSelfUpdate(args []string, stdout io.Writer) (int, error) {
	if len(args) != 1 {
		return 2, errors.New("usage: release-check public-self-update vX.Y.Z")
	}
	version := args[0]
	if !stableVersionRE.MatchString(version) {
		return 2, fmt.Errorf("version must be a stable vX.Y.Z release (got %s)", version)
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	edKeyPath := filepath.Join(root, "internal/update/release-signing-key.ed25519.pem")
	if err := checkRegularNonSymlink(edKeyPath); err != nil {
		return 1, fmt.Errorf("compact release signing key %w", err)
	}
	commitOut, err := execCmd(root, "git", "rev-parse", "--verify", "refs/tags/"+version+"^{commit}")
	if err != nil {
		return 1, fmt.Errorf("local release tag is missing: %s", version)
	}
	targetCommit := strings.TrimSpace(commitOut)
	if !gitObjectIDRE.MatchString(targetCommit) {
		return 1, errors.New("release tag did not resolve to a full commit")
	}
	hostOS, hostArch := runtime.GOOS, runtime.GOARCH
	hostTarget := hostOS + "-" + hostArch
	if !slicesContains(canonicalReleaseTargets, hostTarget) {
		return 1, fmt.Errorf("no standard release asset for %s/%s", hostOS, hostArch)
	}
	rawList, err := execCmd("", "gh", "api", "--hostname", "github.com", "--paginate", "-X", "GET", "repos/"+canaryRepoSlug+"/releases?per_page=100")
	if err != nil {
		return 1, err
	}
	prevVersion, prevLine, err := selectPriorPublicRelease(version, rawList)
	if err != nil {
		return 1, err
	}

	work, err := os.MkdirTemp("", "canary-public-self-update.*")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(work)
	dlDir := filepath.Join(work, "download")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		return 1, err
	}
	assetName := fmt.Sprintf("canary-%s-%s.tar.gz", prevVersion, hostTarget)
	if _, err := execCmd("", "gh", "release", "download", prevVersion, "--repo", "github.com/"+canaryRepoSlug,
		"--dir", dlDir, "--pattern", assetName, "--pattern", "SHA256SUMS", "--pattern", "SHA256SUMS.ed25519"); err != nil {
		return 1, err
	}
	for _, f := range []string{assetName, "SHA256SUMS", "SHA256SUMS.ed25519"} {
		if err := checkRegularNonSymlink(filepath.Join(dlDir, f)); err != nil {
			return 1, fmt.Errorf("prior release asset %s %w", f, err)
		}
	}
	if err := verifyEd25519Detached(edKeyPath, filepath.Join(dlDir, "SHA256SUMS"), filepath.Join(dlDir, "SHA256SUMS.ed25519")); err != nil {
		return 1, fmt.Errorf("prior checksum signature did not verify: %w", err)
	}
	sumsRaw, err := os.ReadFile(filepath.Join(dlDir, "SHA256SUMS"))
	if err != nil {
		return 1, err
	}
	wantSum := ""
	for line := range strings.SplitSeq(string(sumsRaw), "\n") {
		if m := sha256SumLineRE.FindStringSubmatch(line); m != nil && m[2] == assetName {
			wantSum = m[1]
			break
		}
	}
	if wantSum == "" {
		return 1, fmt.Errorf("signed checksums omit %s", assetName)
	}
	actualSum, err := sha256File(filepath.Join(dlDir, assetName))
	if err != nil || actualSum != wantSum {
		return 1, fmt.Errorf("checksum mismatch for %s", assetName)
	}

	prevBin := filepath.Join(work, "previous-canary")
	member := strings.TrimSuffix(assetName, ".tar.gz") + "/canary"
	if err := extractSingleTarGzFile(filepath.Join(dlDir, assetName), member, prevBin); err != nil {
		return 1, err
	}
	if err := assertCanaryVersion(prevBin, prevVersion, "", hostOS, hostArch); err != nil {
		return 1, err
	}
	if err := assertStandardBinary(prevBin); err != nil {
		return 1, err
	}

	installDir := filepath.Join(work, "install")
	runtimeDir := filepath.Join(work, "runtime")
	for _, d := range []string{installDir, runtimeDir, filepath.Join(work, "cache"), filepath.Join(work, "config"), filepath.Join(work, "state"), filepath.Join(work, "home"), filepath.Join(work, "tmp")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return 1, err
		}
	}
	socketPath := filepath.Join(runtimeDir, "canary.sock")
	updateCmd := exec.Command(prevBin, "update", "--no-restart")
	updateCmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + filepath.Join(work, "home"),
		"TMPDIR=" + filepath.Join(work, "tmp"),
		"CANARY_INSTALL_DIR=" + installDir,
		"CANARY_SOCKET=" + socketPath,
		"XDG_CACHE_HOME=" + filepath.Join(work, "cache"),
		"XDG_CONFIG_HOME=" + filepath.Join(work, "config"),
		"XDG_STATE_HOME=" + filepath.Join(work, "state"),
		"XDG_RUNTIME_DIR=" + runtimeDir,
	}
	updateOut, err := updateCmd.CombinedOutput()
	if err != nil {
		return 1, fmt.Errorf("public updater failed: %w\n%s", err, string(updateOut))
	}
	if _, err := os.Lstat(socketPath); !errors.Is(err, os.ErrNotExist) {
		return 1, errors.New("no-restart witness unexpectedly created a daemon socket")
	}
	installedBin := filepath.Join(installDir, "canary")
	if prevLine == "earlier-major" {
		cliUpdate, err := os.ReadFile(filepath.Join(root, "internal/cli/update.go"))
		if err != nil {
			return 1, err
		}
		m := majorUpdateGuideRE.FindSubmatch(cliUpdate)
		if m == nil {
			return 1, errors.New("cannot read majorUpdateGuideURL from internal/cli/update.go")
		}
		guideURL := string(m[1])
		if _, err := os.Lstat(installedBin); !errors.Is(err, os.ErrNotExist) {
			return 1, fmt.Errorf("%s updater installed a binary across a major version", prevVersion)
		}
		logText := string(updateOut)
		if !strings.Contains(logText, version+" is available as a new major version") || !strings.Contains(logText, guideURL) {
			return 1, fmt.Errorf("%s updater did not name %s and %s", prevVersion, version, guideURL)
		}
		fmt.Fprintf(stdout, "check-public-self-update: OK previous=%s target=%s host=%s/%s variant=standard restart=no major=stays-and-names-target\n", prevVersion, version, hostOS, hostArch)
		return 0, nil
	}
	if err := checkRegularNonSymlink(installedBin); err != nil {
		return 1, fmt.Errorf("updater did not install one safe canonical binary: %w", err)
	}
	if err := assertCanaryVersion(installedBin, version, targetCommit, hostOS, hostArch); err != nil {
		return 1, err
	}
	if err := assertStandardBinary(installedBin); err != nil {
		return 1, err
	}
	fmt.Fprintf(stdout, "check-public-self-update: OK previous=%s target=%s host=%s/%s variant=standard restart=no\n", prevVersion, version, hostOS, hostArch)
	return 0, nil
}

func extractSingleTarGzFile(archivePath, memberName, outPath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	found := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Name != memberName {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return errors.New("prior archive member is not a regular file")
		}
		found++
		if found > 1 {
			return errors.New("prior archive contains duplicate binary members")
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		if err := atomicWriteRegular(outPath, data, os.FileMode(hdr.Mode)&0o777); err != nil {
			return err
		}
	}
	if found != 1 {
		return fmt.Errorf("prior archive lacks %s", memberName)
	}
	return nil
}

func assertCanaryVersion(bin, wantVer, wantCommit, wantOS, wantArch string) error {
	out, err := execCmd("", bin, "version", "--json")
	if err != nil {
		return err
	}
	var v struct {
		Program  string `json:"program"`
		Version  string `json:"version"`
		Commit   string `json:"commit"`
		GOOS     string `json:"goos"`
		GOARCH   string `json:"goarch"`
		VCSState string `json:"vcs_state"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		return fmt.Errorf("malformed version evidence: %w", err)
	}
	if v.Program != "canary" || v.Version != wantVer || v.GOOS != wantOS || v.GOARCH != wantArch {
		return fmt.Errorf("version evidence mismatch: %+v", v)
	}
	if wantCommit != "" {
		if v.Commit != wantCommit || len(v.Commit) != 40 {
			return fmt.Errorf("installed commit mismatch: got %q want %q", v.Commit, wantCommit)
		}
		if v.VCSState != "" && v.VCSState != "clean" {
			return fmt.Errorf("installed release reports modified provenance: %q", v.VCSState)
		}
	}
	return nil
}

func assertStandardBinary(bin string) error {
	out, err := execCmd("", "go", "version", "-m", bin)
	if err != nil {
		return fmt.Errorf("cannot inspect binary build settings: %w", err)
	}
	if tradingBuildTagRE.MatchString(out) {
		return errors.New("standard asset carries the trading build tag")
	}
	return nil
}

func slicesContains(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
