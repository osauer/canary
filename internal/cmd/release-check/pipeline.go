// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	pinnedGPGFingerprint = "D98426D48FED85EFA33904694D922A4F922B7D7D"
	canaryRepoSlug       = "osauer/canary"
	distOwnershipMarker  = ".canary-release-output"
)

var (
	hyperserveV2RE     = regexp.MustCompile(`^v2\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	gitObjectIDRE      = regexp.MustCompile(`^[0-9a-f]{40,64}$`)
	sha256HexRE        = regexp.MustCompile(`^[0-9a-f]{64}$`)
	sha256SumLineRE    = regexp.MustCompile(`^([0-9a-f]{64})[ \t]+\*?([A-Za-z0-9._-]+)$`)
	amendmentDateRE    = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	goModToolBlockRE   = regexp.MustCompile(`(?m)^[ \t]*tool[ \t]*\(`)
	transportFailureRE = regexp.MustCompile(`TLS handshake timeout|error sending request|i/o timeout|[Cc]onnection (reset|refused|timed out)|context deadline exceeded|Client\.Timeout exceeded|no such host|[Tt]emporary failure in name resolution|unexpected EOF|(HTTP|status)( code)?:? (429|5[0-9][0-9])`)
	expectedDirectDeps = []string{
		"github.com/BurntSushi/toml",
		"github.com/osauer/hyperserve/v2",
		"github.com/skip2/go-qrcode",
		"golang.org/x/mod",
		"golang.org/x/net",
		"golang.org/x/sys",
		"google.golang.org/protobuf",
		"modernc.org/sqlite",
	}
	retiredModules = []string{
		"github.com/SherClockHolmes/webpush-go",
		"github.com/coder/websocket",
		"github.com/ProtonMail/go-crypto",
		"github.com/cloudflare/circl",
		"github.com/golang-jwt/jwt/v5",
		"github.com/yuin/goldmark",
	}
)

// --- go-deps ---

type goListModule struct {
	Path     string
	Version  string
	Main     bool
	Indirect bool
	Replace  *struct {
		Path    string
		Version string
		Dir     string
	}
}

func cmdGoDeps(args []string, stdout io.Writer) (int, error) {
	witnessRaw := ""
	switch len(args) {
	case 0:
	case 2:
		if args[0] != "--hyperserve-witness-dir" {
			return 2, errors.New("usage: release-check go-deps [--hyperserve-witness-dir DIR]")
		}
		witnessRaw = args[1]
	default:
		return 2, errors.New("usage: release-check go-deps [--hyperserve-witness-dir DIR]")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	out, err := execCmdEnv(root, []string{"GOWORK=off"}, "go", "list", "-m", "-json", "all")
	if err != nil {
		return 1, err
	}
	mods, err := parseGoListModules(out)
	if err != nil {
		return 1, err
	}
	witnessDir := ""
	if witnessRaw != "" {
		resolved, err := filepath.EvalSymlinks(witnessRaw)
		if err != nil {
			return 1, fmt.Errorf("HyperServe witness directory is not readable: %s", witnessRaw)
		}
		abs, err := filepath.Abs(resolved)
		if err != nil {
			return 1, err
		}
		witnessDir = abs
	}
	version, err := validateGoModuleGraph(mods, witnessDir)
	if err != nil {
		return 1, err
	}
	gomodRaw, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return 1, err
	}
	if goModToolBlockRE.Match(gomodRaw) {
		return 1, errors.New("product go.mod contains a tool block; pin developer tools in tools/go.mod")
	}
	for _, req := range []string{"tools/go.mod", "tools/dependencies.go", "tools/docs-html/go.mod"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(req))); err != nil {
			return 1, fmt.Errorf("%s is missing", req)
		}
	}
	for _, modDir := range []string{".", "tools", "tools/docs-html"} {
		args := []string{"mod", "tidy", "-diff"}
		if modDir != "." {
			args = append([]string{"-C", modDir}, args...)
		}
		if _, err := execCmdEnv(root, []string{"GOWORK=off"}, "go", args...); err != nil {
			return 1, fmt.Errorf("go mod tidy -diff (%s): %w", modDir, err)
		}
	}
	authority := fmt.Sprintf("public HyperServe %s authority", version)
	if witnessDir != "" {
		authority = fmt.Sprintf("explicit HyperServe %s witness authority", version)
	}
	fmt.Fprintf(stdout, "go-dependencies: OK (%d direct product modules; %s)\n", len(expectedDirectDeps), authority)
	return 0, nil
}

func parseGoListModules(raw string) ([]goListModule, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	var mods []goListModule
	for {
		var m goListModule
		if err := dec.Decode(&m); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("parse go list -m -json: %w", err)
		}
		mods = append(mods, m)
	}
	return mods, nil
}

func validateGoModuleGraph(mods []goListModule, expectedReplace string) (string, error) {
	var direct []string
	var hsVersion string
	hsCount := 0
	for _, m := range mods {
		if m.Main {
			continue
		}
		if !m.Indirect {
			direct = append(direct, m.Path)
		}
		if slices.Contains(retiredModules, m.Path) {
			return "", fmt.Errorf("retired or build-only module leaked into the product graph: %s", m.Path)
		}
		if m.Path == "github.com/osauer/hyperserve" {
			return "", errors.New("HyperServe v1 module must not appear in the product graph")
		}
		if m.Path == "github.com/osauer/hyperserve/v2" {
			hsCount++
			hsVersion = m.Version
			if !hyperserveV2RE.MatchString(m.Version) {
				return "", fmt.Errorf("HyperServe must be a stable /v2 release (got %q)", m.Version)
			}
			gotReplace := ""
			if m.Replace != nil {
				gotReplace = m.Replace.Dir
			}
			if gotReplace != expectedReplace {
				return "", fmt.Errorf("HyperServe replacement mismatch: got %q, want %q", gotReplace, expectedReplace)
			}
		}
		if m.Replace != nil {
			if expectedReplace == "" {
				return "", fmt.Errorf("the public product graph must not contain any module replacement (%s)", m.Path)
			}
			if m.Path != "github.com/osauer/hyperserve/v2" || m.Replace.Path != expectedReplace || m.Replace.Version != "" || m.Replace.Dir != expectedReplace {
				return "", fmt.Errorf("only permitted replacement is /v2 => %s (found %s)", expectedReplace, m.Path)
			}
		}
	}
	sort.Strings(direct)
	if !slices.Equal(direct, expectedDirectDeps) {
		return "", fmt.Errorf("direct product dependency allowlist changed\nexpected: %v\nactual:   %v", expectedDirectDeps, direct)
	}
	if hsCount != 1 {
		return "", fmt.Errorf("expected exactly one HyperServe /v2 module, found %d", hsCount)
	}
	return hsVersion, nil
}

// --- tag-file ---

func cmdTagFile(args []string, stdout io.Writer) (int, error) {
	if len(args) != 3 {
		return 2, errors.New("usage: release-check tag-file vX.Y.Z repo-relative-path output")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	if err := materializeTagFile(root, args[0], args[1], args[2]); err != nil {
		return 1, err
	}
	fmt.Fprintf(stdout, "tag-file: OK version=%s path=%s\n", args[0], args[1])
	return 0, nil
}

func materializeTagFile(root, version, sourcePath, outputPath string) error {
	if !releaseVersionRE.MatchString(version) {
		return fmt.Errorf("version must look like vX.Y.Z (got %q)", version)
	}
	if !isSafeRepoPath(sourcePath) {
		return fmt.Errorf("source path is not a safe repository path: %q", sourcePath)
	}
	data, err := readTagBlob(root, "refs/tags/"+version+"^{commit}", sourcePath)
	if err != nil {
		return err
	}
	return atomicWriteRegular(outputPath, data, 0o644)
}

func isSafeRepoPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return false
	}
	for part := range strings.SplitSeq(p, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return path.Clean(p) == p
}

func readTagBlob(root, rev, sourcePath string) ([]byte, error) {
	commitOut, err := execCmd(root, "git", "rev-parse", "--verify", rev)
	if err != nil {
		return nil, err
	}
	commit := strings.TrimSpace(commitOut)
	if !gitObjectIDRE.MatchString(commit) {
		return nil, fmt.Errorf("ref %s did not resolve to an exact commit", rev)
	}
	entryOut, err := execCmd(root, "git", "ls-tree", "-z", commit, "--", sourcePath)
	if err != nil {
		return nil, err
	}
	var records []string
	for rec := range strings.SplitSeq(entryOut, "\x00") {
		if rec != "" {
			records = append(records, rec)
		}
	}
	if len(records) != 1 {
		return nil, fmt.Errorf("tagged source is missing or ambiguous: %s", sourcePath)
	}
	meta, listedPath, ok := strings.Cut(records[0], "\t")
	if !ok {
		return nil, errors.New("tagged source has malformed tree metadata")
	}
	fields := strings.Fields(meta)
	if len(fields) != 3 {
		return nil, errors.New("tagged source has malformed tree metadata")
	}
	mode, kind, oid := fields[0], fields[1], fields[2]
	if (mode != "100644" && mode != "100755") || kind != "blob" || !gitObjectIDRE.MatchString(oid) || listedPath != sourcePath {
		return nil, fmt.Errorf("tagged source is not a regular file: %s", sourcePath)
	}
	cmd := exec.Command("git", "-C", root, "cat-file", "blob", oid)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git cat-file blob %s: %s", oid, strings.TrimSpace(errBuf.String()))
	}
	return out.Bytes(), nil
}

func checkRegularNonSymlink(p string) error {
	info, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("missing or unreadable: %s", p)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("unsafe (not a regular file): %s", p)
	}
	return nil
}

func atomicWriteRegular(dest string, data []byte, mode os.FileMode) error {
	parent := filepath.Dir(dest)
	pInfo, err := os.Lstat(parent)
	if err != nil || pInfo.Mode()&os.ModeSymlink != 0 || !pInfo.IsDir() {
		return fmt.Errorf("output directory is missing or unsafe: %s", parent)
	}
	if info, err := os.Lstat(dest); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("output is unsafe: %s", dest)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(parent, "."+filepath.Base(dest)+".*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, dest)
}

// --- render-notes ---

func cmdRenderNotes(args []string) (int, error) {
	if len(args) != 4 {
		return 2, errors.New("usage: release-check render-notes vX.Y.Z CHANGELOG.md release-notes-template.md output")
	}
	version, changelogPath, templatePath, outputPath := args[0], args[1], args[2], args[3]
	if !releaseVersionRE.MatchString(version) {
		return 1, fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	for _, input := range []string{changelogPath, templatePath} {
		if err := checkRegularNonSymlink(input); err != nil {
			return 1, fmt.Errorf("input %w", err)
		}
	}
	changelogBytes, err := os.ReadFile(changelogPath)
	if err != nil {
		return 1, err
	}
	templateBytes, err := os.ReadFile(templatePath)
	if err != nil {
		return 1, err
	}
	rendered, err := renderReleaseNotes(version, string(changelogBytes), string(templateBytes))
	if err != nil {
		return 1, err
	}
	if err := atomicWriteRegular(outputPath, []byte(rendered), 0o644); err != nil {
		return 1, err
	}
	return 0, nil
}

func renderReleaseNotes(version, changelog, tmpl string) (string, error) {
	m := releaseVersionRE.FindStringSubmatch(version)
	if m == nil {
		return "", fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	whatsNewRE := regexp.MustCompile(`^### What.s new$`)
	verPrefix := "## " + version + " "

	changelogLines := splitPreserveLines(changelog)
	var highlights []string
	var bodyLines []string
	inVer, inNew := false, false
	for _, line := range changelogLines {
		if strings.HasPrefix(line, "## v") && len(line) > 4 && line[4] >= '0' && line[4] <= '9' {
			if inVer {
				break
			}
			inVer = strings.HasPrefix(line, verPrefix)
			continue
		}
		if !inVer {
			continue
		}
		if whatsNewRE.MatchString(line) {
			inNew = true
			continue
		}
		if inNew && strings.HasPrefix(line, "###") {
			inNew = false
		}
		if inNew {
			highlights = append(highlights, line)
		} else {
			bodyLines = append(bodyLines, line)
		}
	}

	var goInstallLine string
	switch {
	case major == 2:
		goInstallLine = fmt.Sprintf("- **`go install` (maintained v2 line)**: `go install github.com/osauer/canary/v2/cmd/canary@%s` (or `@latest`).", version)
	case major >= 4:
		goInstallLine = fmt.Sprintf("- **Go module**: `go get github.com/osauer/canary/v%d@%s` for the daemon client (`pkg/canary`) and `pkg/ibkr`. Install the binary with the signed installer or the release assets above.", major, version)
	case minor >= 38:
		goInstallLine = fmt.Sprintf("- **Go module**: `go get github.com/osauer/canary/v3@%s` for the daemon client and `pkg/ibkr`. Install the binary with the signed installer or the release assets above.", version)
	default:
		goInstallLine = "- **Go module and source-built CLI**: product v3 and later ship through the signed installer and release assets above. The public Go module remains on its maintained v2 line; `go install github.com/osauer/canary/v2/cmd/canary@latest` installs the newest v2 release, not this product release."
	}

	var out []string
	for _, line := range splitPreserveLines(tmpl) {
		line = strings.ReplaceAll(line, "__VERSION__", version)
		switch {
		case strings.Contains(line, "__HIGHLIGHTS__"):
			out = append(out, highlights...)
		case strings.Contains(line, "__GO_INSTALL__"):
			out = append(out, goInstallLine)
		default:
			out = append(out, line)
		}
	}
	out = append(out, bodyLines...)
	return strings.Join(out, "\n") + "\n", nil
}

func splitPreserveLines(s string) []string {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// --- auth-preflight ---

func cmdAuthPreflight(args []string, stdout io.Writer) (int, error) {
	if len(args) < 1 || len(args) > 2 {
		return 2, errors.New("usage: release-check auth-preflight <mcp-publisher> [login-method]")
	}
	publisher := args[0]
	autoLogin := os.Getenv("MCP_REGISTRY_AUTO_LOGIN")
	if autoLogin == "" {
		autoLogin = "1"
	}
	if _, err := exec.LookPath("gh"); err != nil {
		return 1, errors.New("gh CLI not on PATH; brew install gh")
	}
	if _, err := execCmd("", "gh", "auth", "status", "--hostname", "github.com"); err != nil {
		return 1, errors.New("gh auth for github.com is invalid or expired — run 'gh auth login --hostname github.com', then retry")
	}
	fmt.Fprintln(stdout, "release-auth-preflight: gh auth OK")
	if _, err := exec.LookPath(publisher); err != nil {
		return 1, fmt.Errorf("mcp-publisher not found at %q — the registry-publish leg would strand", publisher)
	}
	if autoLogin != "1" {
		return 1, errors.New("MCP_REGISTRY_AUTO_LOGIN=0 disables the local device-code fallback if Actions OIDC fails — drop the override")
	}
	cfgHome := os.Getenv("XDG_CONFIG_HOME")
	if cfgHome == "" {
		home, _ := os.UserHomeDir()
		cfgHome = filepath.Join(home, ".config")
	}
	tokenFile := filepath.Join(cfgHome, "mcp-publisher", "token.json")
	if rem, ok := registryJWTRemainingMinutes(tokenFile); ok {
		if rem > 0 {
			fmt.Fprintf(stdout, "release-auth-preflight: stored registry JWT has %dm left — it is not used by the normal Actions OIDC path\n", rem)
		} else {
			fmt.Fprintf(stdout, "release-auth-preflight: stored registry JWT expired %dm ago (normal: registry JWTs live ~5 minutes)\n", -rem)
		}
	} else {
		fmt.Fprintf(stdout, "release-auth-preflight: no readable registry JWT at %s (normal between releases)\n", tokenFile)
	}
	fmt.Fprintln(stdout, "release-auth-preflight: REMINDER: the device code is needed only if the Actions OIDC workflow fails; if fallback starts near the END of the pipeline, be ready to use a browser within ~1 minute")
	return 0, nil
}

func registryJWTRemainingMinutes(tokenFile string) (int, bool) {
	raw, err := os.ReadFile(tokenFile)
	if err != nil {
		return 0, false
	}
	var doc struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return 0, false
	}
	parts := strings.Split(doc.Token, ".")
	if len(parts) < 2 {
		return 0, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return 0, false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp == 0 {
		return 0, false
	}
	diff := claims.Exp - time.Now().Unix()
	if diff < 0 {
		return int((diff - 59) / 60), true
	}
	return int(diff / 60), true
}

// --- with-tag ---

func cmdWithTag(args []string, stdout io.Writer) (int, error) {
	if len(args) < 2 {
		return 2, errors.New("usage: release-check with-tag vX.Y.Z <command> [args...]")
	}
	version := args[0]
	if !releaseVersionRE.MatchString(version) {
		return 2, fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	commitOut, err := execCmd(root, "git", "rev-parse", "--verify", "refs/tags/"+version+"^{commit}")
	if err != nil {
		return 1, err
	}
	tagCommit := strings.TrimSpace(commitOut)
	tmpRoot, err := os.MkdirTemp("", "canary-release-checkout.*")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(tmpRoot)
	srcDir := filepath.Join(tmpRoot, "source")
	if _, err := execCmd("", "git", "clone", "--quiet", "--no-checkout", root, srcDir); err != nil {
		return 1, err
	}
	if _, err := execCmd(srcDir, "git", "checkout", "--quiet", "--detach", tagCommit); err != nil {
		return 1, err
	}
	actualOut, err := execCmd(srcDir, "git", "rev-parse", "HEAD")
	if err != nil {
		return 1, err
	}
	statusOut, err := execCmd(srcDir, "git", "status", "--porcelain")
	if err != nil {
		return 1, err
	}
	if strings.TrimSpace(actualOut) != tagCommit || strings.TrimSpace(statusOut) != "" {
		return 1, errors.New("isolated checkout is not the clean requested tag")
	}
	fmt.Fprintf(stdout, "==> assembling %s from isolated tag checkout %s\n", version, tagCommit)
	cmd := exec.Command(args[1], args[2:]...)
	cmd.Dir = srcDir
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), err
		}
		return 1, err
	}
	return 0, nil
}

// --- upload-assets ---

func cmdUploadAssets(args []string, stdout io.Writer) (int, error) {
	if len(args) < 2 {
		return 2, errors.New("usage: release-check upload-assets vX.Y.Z asset-path [asset-path...]")
	}
	version := args[0]
	assets := args[1:]
	if !releaseVersionRE.MatchString(version) {
		return 2, fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	jobs := 4
	if raw := os.Getenv("RELEASE_UPLOAD_JOBS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 12 {
			return 2, fmt.Errorf("RELEASE_UPLOAD_JOBS must be 1-12 (got %s)", raw)
		}
		jobs = n
	}
	for _, a := range assets {
		if err := checkRegularNonSymlink(a); err != nil {
			return 1, fmt.Errorf("asset %w", err)
		}
		base := filepath.Base(a)
		if base == "" || unsafeAssetRE.MatchString(base) {
			return 1, fmt.Errorf("unsafe asset name: %s", base)
		}
	}
	draftCount := 0
	for _, delay := range []time.Duration{0, 1, 2, 3, 4} {
		if delay > 0 {
			time.Sleep(delay * time.Second)
		}
		out, err := execCmd("", "gh", "api", "--hostname", "github.com", "repos/"+canaryRepoSlug+"/releases?per_page=100")
		if err != nil {
			return 1, err
		}
		var list []struct {
			Draft   bool   `json:"draft"`
			TagName string `json:"tag_name"`
		}
		if err := json.Unmarshal([]byte(out), &list); err != nil {
			return 1, fmt.Errorf("malformed release list: %w", err)
		}
		draftCount = 0
		for _, r := range list {
			if r.Draft && r.TagName == version {
				draftCount++
			}
		}
		if draftCount != 0 {
			break
		}
	}
	if draftCount != 1 {
		return 1, fmt.Errorf("expected exactly one staged draft for %s, found %d", version, draftCount)
	}
	fmt.Fprintf(stdout, "upload-assets: uploading %d assets to the %s draft (%d at a time)\n", len(assets), version, jobs)
	sem := make(chan struct{}, jobs)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for _, asset := range assets {
		wg.Add(1)
		sem <- struct{}{}
		go func(a string) {
			defer wg.Done()
			defer func() { <-sem }()
			if _, err := execCmd("", "gh", "release", "upload", version, a, "--repo", "github.com/"+canaryRepoSlug); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
			}
		}(asset)
	}
	wg.Wait()
	if firstErr != nil {
		return 1, fmt.Errorf("at least one asset upload failed for %s: %w", version, firstErr)
	}
	fmt.Fprintf(stdout, "upload-assets: all assets uploaded to the %s draft\n", version)
	return 0, nil
}

// --- hydrate-assets ---

func cmdHydrateAssets(args []string, stdout io.Writer) (int, error) {
	if len(args) != 2 {
		return 2, errors.New("usage: release-check hydrate-assets vX.Y.Z /absolute/repository/dist")
	}
	version, distArg := args[0], args[1]
	if !releaseVersionRE.MatchString(version) {
		return 2, fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	if !filepath.IsAbs(distArg) {
		return 2, errors.New("dist directory must be absolute")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return 1, err
	}
	expectedDist := filepath.Join(root, "dist")
	distParent, err := filepath.EvalSymlinks(filepath.Dir(distArg))
	if err != nil || filepath.Base(distArg) != "dist" || filepath.Join(distParent, "dist") != expectedDist {
		return 2, fmt.Errorf("dist must be this repository's output: %s", expectedDist)
	}
	ownership := fmt.Sprintf("format=canary-release-output-v1\nrepository=%s\npath=%s\n", root, expectedDist)
	checkOwned := func() error {
		info, err := os.Lstat(expectedDist)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return errors.New("existing output is not an owned directory")
		}
		marker := filepath.Join(expectedDist, distOwnershipMarker)
		if err := checkRegularNonSymlink(marker); err != nil {
			return errors.New("existing output lacks a regular ownership marker")
		}
		raw, err := os.ReadFile(marker)
		if err != nil || string(raw) != ownership {
			return errors.New("existing output ownership marker does not match this repository")
		}
		return nil
	}
	if _, err := os.Lstat(expectedDist); err == nil {
		if err := checkOwned(); err != nil {
			return 1, err
		}
	}
	stageDir, err := os.MkdirTemp(root, ".canary-release-output.*")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(stageDir)
	if err := os.WriteFile(filepath.Join(stageDir, distOwnershipMarker), []byte(ownership), 0o644); err != nil {
		return 1, err
	}
	dlArgs := []string{"release", "download", version, "--repo", "github.com/" + canaryRepoSlug, "--dir", stageDir}
	for _, target := range canonicalReleaseTargets {
		dlArgs = append(dlArgs, "--pattern", fmt.Sprintf("canary-%s-%s.tar.gz", version, target))
		dlArgs = append(dlArgs, "--pattern", fmt.Sprintf("canary-trading-%s-%s.tar.gz", version, target))
	}
	for _, name := range []string{fmt.Sprintf("canary-%s.mcpb", version), "canary.mcpb", "SHA256SUMS", "SHA256SUMS.asc", "SHA256SUMS.ed25519"} {
		dlArgs = append(dlArgs, "--pattern", name)
	}
	if _, err := execCmd("", "gh", dlArgs...); err != nil {
		return 1, err
	}
	if err := verifyGitHubRelease(root, version, stageDir, "published", stdout); err != nil {
		return 1, err
	}
	if _, err := os.Lstat(expectedDist); err == nil {
		if err := checkOwned(); err != nil {
			return 1, err
		}
		if err := os.RemoveAll(expectedDist); err != nil {
			return 1, err
		}
	}
	if err := os.Rename(stageDir, expectedDist); err != nil {
		return 1, err
	}
	fmt.Fprintf(stdout, "hydrate-assets: OK version=%s assets=13\n", version)
	return 0, nil
}

// --- github-release ---

type ghReleaseAsset struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	State  string `json:"state"`
	Digest string `json:"digest"`
}

type ghReleaseDoc struct {
	TagName     string           `json:"tag_name"`
	Name        string           `json:"name"`
	Body        string           `json:"body"`
	Draft       *bool            `json:"draft"`
	Prerelease  *bool            `json:"prerelease"`
	PublishedAt string           `json:"published_at"`
	Assets      []ghReleaseAsset `json:"assets"`
}

func cmdGitHubRelease(args []string, stdout io.Writer) (int, error) {
	if len(args) != 2 {
		return 2, errors.New("usage: release-check github-release vX.Y.Z dist-dir")
	}
	version, distDir := args[0], args[1]
	stage := os.Getenv("CHECK_GITHUB_RELEASE_STAGE")
	if stage == "" {
		stage = "published"
	}
	if stage != "published" && stage != "draft" {
		return 2, fmt.Errorf("CHECK_GITHUB_RELEASE_STAGE must be published or draft (got %s)", stage)
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	if err := verifyGitHubRelease(root, version, distDir, stage, stdout); err != nil {
		return 1, err
	}
	return 0, nil
}

func verifyGitHubRelease(root, version, distDir, stage string, stdout io.Writer) error {
	if !releaseVersionRE.MatchString(version) {
		return fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	dInfo, err := os.Lstat(distDir)
	if err != nil || dInfo.Mode()&os.ModeSymlink != 0 || !dInfo.IsDir() {
		return fmt.Errorf("dist directory is missing or unsafe: %s", distDir)
	}
	gpgKeyPath := filepath.Join(root, "internal/update/release-signing-key.asc")
	fpPath := filepath.Join(root, "internal/update/release-signing-key.fingerprint")
	edKeyPath := filepath.Join(root, "internal/update/release-signing-key.ed25519.pem")
	for _, p := range []string{gpgKeyPath, fpPath, edKeyPath} {
		if err := checkRegularNonSymlink(p); err != nil {
			return fmt.Errorf("release signing key material %w", err)
		}
	}
	fpRaw, err := os.ReadFile(fpPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(fpRaw)) != pinnedGPGFingerprint {
		return errors.New("release-signing fingerprint does not match the pinned Canary release identity")
	}

	work, err := os.MkdirTemp("", "canary-github-release-check.*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	// Keep GPG homedir short under /tmp to stay inside Unix socket path limits.
	keyringDir, err := os.MkdirTemp("/tmp", "canary-gh-gpg.*")
	if err != nil {
		return err
	}
	defer func() {
		_ = exec.Command("gpgconf", "--homedir", keyringDir, "--kill", "gpg-agent").Run()
		_ = os.RemoveAll(keyringDir)
	}()
	if err := os.Chmod(keyringDir, 0o700); err != nil {
		return err
	}
	if _, err := execCmd("", "gpg", "--homedir", keyringDir, "--batch", "--quiet", "--import", gpgKeyPath); err != nil {
		return fmt.Errorf("could not import canonical release-signing key: %w", err)
	}
	fpOut, err := execCmd("", "gpg", "--homedir", keyringDir, "--batch", "--with-colons", "--fingerprint")
	if err != nil {
		return err
	}
	var primaryFPs []string
	wantPrimary := false
	for line := range strings.SplitSeq(fpOut, "\n") {
		parts := strings.Split(line, ":")
		if len(parts) > 0 && parts[0] == "pub" {
			wantPrimary = true
		} else if wantPrimary && len(parts) > 9 && parts[0] == "fpr" {
			primaryFPs = append(primaryFPs, parts[9])
			wantPrimary = false
		}
	}
	if len(primaryFPs) != 1 || primaryFPs[0] != pinnedGPGFingerprint {
		return errors.New("canonical key file does not contain exactly the pinned Canary release identity")
	}

	downloadDir := filepath.Join(work, "download")
	if err := os.MkdirAll(downloadDir, 0o755); err != nil {
		return err
	}
	var rel ghReleaseDoc
	if stage == "draft" {
		listOut, err := execCmd("", "gh", "api", "--hostname", "github.com", "-X", "GET", "repos/"+canaryRepoSlug+"/releases?per_page=100")
		if err != nil {
			return err
		}
		var list []ghReleaseDoc
		if err := json.Unmarshal([]byte(listOut), &list); err != nil {
			return fmt.Errorf("malformed release list: %w", err)
		}
		var drafts []ghReleaseDoc
		for _, r := range list {
			if r.Draft != nil && *r.Draft && r.TagName == version {
				drafts = append(drafts, r)
			}
		}
		if len(drafts) != 1 {
			return fmt.Errorf("expected exactly one staged draft for %s, found %d", version, len(drafts))
		}
		rel = drafts[0]
		for _, wanted := range []string{"SHA256SUMS", "SHA256SUMS.asc", "SHA256SUMS.ed25519"} {
			var assetID int64
			for _, a := range rel.Assets {
				if a.Name == wanted {
					assetID = a.ID
					break
				}
			}
			if assetID == 0 {
				return fmt.Errorf("draft lacks asset %s", wanted)
			}
			cmd := exec.Command("gh", "api", "--hostname", "github.com", "-H", "Accept: application/octet-stream", fmt.Sprintf("repos/%s/releases/assets/%d", canaryRepoSlug, assetID))
			raw, err := cmd.Output()
			if err != nil {
				return fmt.Errorf("download draft asset %s: %w", wanted, err)
			}
			if err := os.WriteFile(filepath.Join(downloadDir, wanted), raw, 0o644); err != nil {
				return err
			}
		}
	} else {
		relOut, err := execCmd("", "gh", "api", "--hostname", "github.com", "-X", "GET", "repos/"+canaryRepoSlug+"/releases/tags/"+version)
		if err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(relOut), &rel); err != nil {
			return fmt.Errorf("malformed release JSON: %w", err)
		}
		if _, err := execCmd("", "gh", "release", "download", version, "--repo", "github.com/"+canaryRepoSlug,
			"--dir", downloadDir, "--pattern", "SHA256SUMS", "--pattern", "SHA256SUMS.asc", "--pattern", "SHA256SUMS.ed25519"); err != nil {
			return err
		}
	}

	changelogRaw, err := readTagBlob(root, "refs/tags/"+version+"^{commit}", "CHANGELOG.md")
	if err != nil {
		return err
	}
	templateRaw, err := readTagBlob(root, "refs/tags/"+version+"^{commit}", ".github/release-notes-template.md")
	if err != nil {
		return err
	}
	expectedBody, err := renderReleaseNotes(version, string(changelogRaw), string(templateRaw))
	if err != nil {
		return err
	}
	if err := validateGitHubReleaseDoc(root, version, distDir, downloadDir, stage, rel, expectedBody, stdout); err != nil {
		return err
	}
	if _, err := execCmd("", "gpg", "--homedir", keyringDir, "--batch", "--no-auto-key-retrieve",
		"--verify", filepath.Join(downloadDir, "SHA256SUMS.asc"), filepath.Join(downloadDir, "SHA256SUMS")); err != nil {
		return errors.New("remote checksum signature did not verify against the pinned Canary release identity")
	}
	if err := verifyEd25519Detached(edKeyPath, filepath.Join(downloadDir, "SHA256SUMS"), filepath.Join(downloadDir, "SHA256SUMS.ed25519")); err != nil {
		return fmt.Errorf("remote compact checksum signature did not verify: %w", err)
	}
	fmt.Fprintf(stdout, "github-release: OK version=%s assets=13\n", version)
	return nil
}

func validateGitHubReleaseDoc(root, version, distDir, downloadDir, stage string, rel ghReleaseDoc, expectedBody string, stdout io.Writer) error {
	if rel.TagName != version {
		return errors.New("release tag_name mismatch")
	}
	if stage == "draft" {
		if rel.Draft == nil || !*rel.Draft {
			return errors.New("staged release is not a draft")
		}
	} else {
		if rel.Draft == nil || *rel.Draft {
			return errors.New("release is draft or lacks draft=false")
		}
		if strings.TrimSpace(rel.PublishedAt) == "" {
			return errors.New("release is not published")
		}
	}
	if rel.Prerelease == nil || *rel.Prerelease {
		return errors.New("release is prerelease or lacks prerelease=false")
	}
	if strings.TrimSpace(rel.Name) == "" {
		return errors.New("release title is missing")
	}
	if rel.Body != expectedBody {
		if err := verifyNotesAmendment(root, version, stage, expectedBody, rel.Body); err != nil {
			return fmt.Errorf("release body differs from the immutable tag; no matching committed amendment: %w", err)
		}
		fmt.Fprintf(stdout, "github-release: approved notes amendment matched for %s\n", version)
	}

	payloads := map[string]bool{
		fmt.Sprintf("canary-%s.mcpb", version): true,
		"canary.mcpb":                          true,
	}
	for _, t := range canonicalReleaseTargets {
		payloads[fmt.Sprintf("canary-%s-%s.tar.gz", version, t)] = true
		payloads[fmt.Sprintf("canary-trading-%s-%s.tar.gz", version, t)] = true
	}
	expected := map[string]bool{
		"SHA256SUMS":         true,
		"SHA256SUMS.asc":     true,
		"SHA256SUMS.ed25519": true,
	}
	for k := range payloads {
		expected[k] = true
	}

	byName := make(map[string]string, len(rel.Assets))
	for _, a := range rel.Assets {
		if a.Name == "" {
			return errors.New("malformed asset record")
		}
		if _, dup := byName[a.Name]; dup {
			return fmt.Errorf("duplicate asset %s", a.Name)
		}
		if a.State != "uploaded" {
			return fmt.Errorf("asset %s is not uploaded", a.Name)
		}
		digest, ok := strings.CutPrefix(a.Digest, "sha256:")
		if !ok || !sha256HexRE.MatchString(digest) {
			return fmt.Errorf("asset %s lacks a canonical sha256 digest", a.Name)
		}
		byName[a.Name] = digest
	}
	if len(byName) != len(expected) {
		return fmt.Errorf("asset inventory count mismatch (got %d, want %d)", len(byName), len(expected))
	}
	for k := range expected {
		if _, ok := byName[k]; !ok {
			return fmt.Errorf("asset inventory missing %s", k)
		}
	}

	for _, name := range []string{"SHA256SUMS", "SHA256SUMS.asc", "SHA256SUMS.ed25519"} {
		remotePath := filepath.Join(downloadDir, name)
		localPath := filepath.Join(distDir, name)
		if err := checkRegularNonSymlink(remotePath); err != nil {
			return err
		}
		if err := checkRegularNonSymlink(localPath); err != nil {
			return err
		}
		rBytes, err := os.ReadFile(remotePath)
		if err != nil {
			return err
		}
		lBytes, err := os.ReadFile(localPath)
		if err != nil {
			return err
		}
		if !bytes.Equal(rBytes, lBytes) {
			return fmt.Errorf("remote %s differs from local file", name)
		}
		sum := sha256Hex(rBytes)
		if byName[name] != sum {
			return fmt.Errorf("GitHub digest mismatch for %s", name)
		}
	}

	sumsRaw, err := os.ReadFile(filepath.Join(downloadDir, "SHA256SUMS"))
	if err != nil {
		return err
	}
	sumEntries := map[string]string{}
	for idx, line := range splitPreserveLines(string(sumsRaw)) {
		m := sha256SumLineRE.FindStringSubmatch(line)
		if m == nil {
			return fmt.Errorf("malformed SHA256SUMS line %d", idx+1)
		}
		if _, dup := sumEntries[m[2]]; dup {
			return fmt.Errorf("duplicate checksum entry %s", m[2])
		}
		sumEntries[m[2]] = m[1]
	}
	if len(sumEntries) != len(payloads) {
		return errors.New("SHA256SUMS payload inventory is not exact")
	}
	for k := range payloads {
		if _, ok := sumEntries[k]; !ok {
			return fmt.Errorf("SHA256SUMS missing payload %s", k)
		}
	}
	if sumEntries[fmt.Sprintf("canary-%s.mcpb", version)] != sumEntries["canary.mcpb"] {
		return errors.New("stable MCPB alias differs from the versioned bundle")
	}

	entries, err := os.ReadDir(distDir)
	if err != nil {
		return err
	}
	localPayloads := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() && (strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".mcpb")) {
			localPayloads[name] = true
		}
	}
	if len(localPayloads) != len(payloads) {
		return errors.New("local payload inventory is not exact")
	}
	for name := range payloads {
		p := filepath.Join(distDir, name)
		if err := checkRegularNonSymlink(p); err != nil {
			return fmt.Errorf("local payload %s %w", name, err)
		}
		actual, err := sha256File(p)
		if err != nil {
			return err
		}
		if sumEntries[name] != actual {
			return fmt.Errorf("local payload checksum mismatch for %s", name)
		}
		if byName[name] != actual {
			return fmt.Errorf("GitHub digest mismatch for %s", name)
		}
	}
	return nil
}

func verifyNotesAmendment(root, version, stage, expectedBody, actualBody string) error {
	if stage != "published" {
		return errors.New("only published text can have an amendment")
	}
	raw, err := readTagBlob(root, "HEAD^{commit}", ".github/release-note-amendments.json")
	if err != nil {
		return err
	}
	var policy struct {
		SchemaVersion int `json:"schema_version"`
		Amendments    map[string]struct {
			TagObject          string `json:"tag_object"`
			Commit             string `json:"commit"`
			OriginalBodySHA256 string `json:"original_body_sha256"`
			ApprovedBodySHA256 string `json:"approved_body_sha256"`
			ApprovedOn         string `json:"approved_on"`
			Approval           string `json:"approval"`
		} `json:"amendments"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&policy); err != nil {
		return fmt.Errorf("invalid amendment policy: %w", err)
	}
	if policy.SchemaVersion != 1 || policy.Amendments == nil {
		return errors.New("invalid amendment policy")
	}
	a, ok := policy.Amendments[version]
	if !ok {
		return fmt.Errorf("no amendment for %s", version)
	}
	if strings.TrimSpace(a.Approval) == "" || !amendmentDateRE.MatchString(a.ApprovedOn) {
		return errors.New("invalid amendment metadata")
	}
	if !gitObjectIDRE.MatchString(a.TagObject) || !gitObjectIDRE.MatchString(a.Commit) {
		return errors.New("invalid Git identity")
	}
	if !sha256HexRE.MatchString(a.OriginalBodySHA256) || !sha256HexRE.MatchString(a.ApprovedBodySHA256) {
		return errors.New("invalid notes digest")
	}
	tagRef := "refs/tags/" + version
	tagType, err := execCmd(root, "git", "cat-file", "-t", tagRef)
	if err != nil || strings.TrimSpace(tagType) != "tag" {
		return errors.New("amendment tag is not an annotated tag")
	}
	tagObj, err := execCmd(root, "git", "rev-parse", tagRef)
	if err != nil || strings.TrimSpace(tagObj) != a.TagObject {
		return errors.New("amendment tag object mismatch")
	}
	tagCommit, err := execCmd(root, "git", "rev-parse", tagRef+"^{commit}")
	if err != nil || strings.TrimSpace(tagCommit) != a.Commit {
		return errors.New("amendment tag commit mismatch")
	}
	if sha256Hex([]byte(expectedBody)) != a.OriginalBodySHA256 {
		return errors.New("amendment original notes mismatch")
	}
	if sha256Hex([]byte(actualBody)) != a.ApprovedBodySHA256 {
		return errors.New("amendment approved notes mismatch")
	}
	return nil
}

func verifyEd25519Detached(publicPath, inputPath, signaturePath string) error {
	pubPEM, err := os.ReadFile(publicPath)
	if err != nil {
		return err
	}
	block, rest := pem.Decode(pubPEM)
	if block == nil || block.Type != "PUBLIC KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return errors.New("public key must contain exactly one PKIX PUBLIC KEY PEM block")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return err
	}
	pub, ok := parsed.(ed25519.PublicKey)
	if !ok {
		return errors.New("public key is not Ed25519")
	}
	msg, err := os.ReadFile(inputPath)
	if err != nil {
		return err
	}
	enc, err := os.ReadFile(signaturePath)
	if err != nil {
		return err
	}
	sig, err := base64.RawStdEncoding.DecodeString(strings.TrimSpace(string(enc)))
	if err != nil || len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, msg, sig) {
		return errors.New("Ed25519 signature did not verify")
	}
	return nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func sha256File(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// --- retry-transport ---

func cmdRetryTransport(args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 {
		return 2, errors.New("usage: release-check retry-transport <command> [args...]")
	}
	rawDelays := os.Getenv("RETRY_TRANSPORT_DELAYS")
	if rawDelays == "" {
		rawDelays = "5 15 30"
	}
	var delays []time.Duration
	for tok := range strings.FieldsSeq(rawDelays) {
		sec, err := strconv.Atoi(tok)
		if err != nil || sec < 0 {
			return 2, errors.New("RETRY_TRANSPORT_DELAYS must be whole seconds")
		}
		delays = append(delays, time.Duration(sec)*time.Second)
	}
	for attempt := 1; ; attempt++ {
		cmd := exec.Command(args[0], args[1:]...)
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		_, _ = stdout.Write(outBuf.Bytes())
		_, _ = stderr.Write(errBuf.Bytes())
		if err == nil {
			return 0, nil
		}
		code := 1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		}
		combined := outBuf.String() + "\n" + errBuf.String()
		if attempt > len(delays) || !transportFailureRE.MatchString(combined) {
			return code, err
		}
		delay := delays[attempt-1]
		fmt.Fprintf(stderr, "retry-transport: attempt %d of %d did not reach the server; again in %ds\n", attempt, len(delays)+1, int(delay.Seconds()))
		time.Sleep(delay)
	}
}

func execCmdEnv(dir string, extraEnv []string, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), extraEnv...)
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
