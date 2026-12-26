// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateGoModuleGraph(t *testing.T) {
	base := func(hsVersion string, repDir string) []goListModule {
		var mods []goListModule
		for _, dep := range expectedDirectDeps {
			m := goListModule{Path: dep, Version: "v1.0.0"}
			if dep == "github.com/osauer/hyperserve/v2" {
				m.Version = hsVersion
				if repDir != "" {
					m.Replace = &struct {
						Path    string
						Version string
						Dir     string
					}{Path: repDir, Dir: repDir}
				}
			}
			mods = append(mods, m)
		}
		return mods
	}

	if v, err := validateGoModuleGraph(base("v2.12.0", ""), ""); err != nil || v != "v2.12.0" {
		t.Fatalf("public graph failed: v=%q err=%v", v, err)
	}
	if _, err := validateGoModuleGraph(base("v2.12.0", "/tmp/hs"), "/tmp/hs"); err != nil {
		t.Fatalf("witness graph failed: %v", err)
	}
	if _, err := validateGoModuleGraph(base("v2.12.0", "/tmp/hs"), ""); err == nil {
		t.Fatal("expected unexpected replace to fail")
	}
	if _, err := validateGoModuleGraph(base("v2.12.0-rc.1", ""), ""); err == nil {
		t.Fatal("expected prerelease HyperServe to fail")
	}
	withV1 := append(base("v2.12.0", ""), goListModule{Path: "github.com/osauer/hyperserve", Version: "v1.6.0", Indirect: true})
	if _, err := validateGoModuleGraph(withV1, ""); err == nil {
		t.Fatal("expected HyperServe v1 to fail")
	}
	withRetired := append(base("v2.12.0", ""), goListModule{Path: "github.com/yuin/goldmark", Version: "v1.7.0", Indirect: true})
	if _, err := validateGoModuleGraph(withRetired, ""); err == nil {
		t.Fatal("expected retired module to fail")
	}
}

func TestRenderReleaseNotesContracts(t *testing.T) {
	root, err := repoTopLevel()
	if err != nil {
		t.Fatal(err)
	}
	changelogBytes, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	if archiveBytes, err := os.ReadFile(filepath.Join(root, "docs/reference/changelog-archive.md")); err == nil {
		changelogBytes = append(append(changelogBytes, '\n'), archiveBytes...)
	}
	tmplBytes, err := os.ReadFile(filepath.Join(root, ".github/release-notes-template.md"))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := string(tmplBytes)
	for _, pinned := range []string{"blob/__VERSION__/SECURITY.md", "blob/__VERSION__/docs/operate/orders.md", "raw.githubusercontent.com/osauer/canary/main/install.sh"} {
		if !strings.Contains(tmpl, pinned) {
			t.Errorf("release-notes-template.md missing %q", pinned)
		}
	}
	if strings.Contains(tmpl, "github.com/osauer/canary/blob/main/") || strings.Contains(tmpl, "raw.githubusercontent.com/osauer/ibkr/") {
		t.Error("release-notes-template.md contains moving or legacy link")
	}

	cases := []struct {
		version string
		want    string
		forbid  string
	}{
		{"v2.8.4", "github.com/osauer/canary/v2/cmd/canary@v2.8.4", ""},
		{"v3.0.0", "public Go module remains on its maintained v2 line", "github.com/osauer/canary/v2/cmd/canary@v3."},
		{"v3.38.0", "go get github.com/osauer/canary/v3@v3.38.0", ""},
		{"v4.0.0", "go get github.com/osauer/canary/v4@v4.0.0", ""},
	}
	for _, tc := range cases {
		out, err := renderReleaseNotes(tc.version, string(changelogBytes), tmpl)
		if err != nil {
			t.Fatalf("%s: %v", tc.version, err)
		}
		if !strings.Contains(out, tc.want) {
			t.Errorf("%s: missing %q", tc.version, tc.want)
		}
		if tc.forbid != "" && strings.Contains(out, tc.forbid) {
			t.Errorf("%s: unexpectedly contained %q", tc.version, tc.forbid)
		}
		for _, marker := range []string{"__GO_INSTALL__", "__VERSION__", "__HIGHLIGHTS__"} {
			if strings.Contains(out, marker) {
				t.Errorf("%s: unresolved marker %s", tc.version, marker)
			}
		}
	}
}

func TestSafeRepoPathAndTagFile(t *testing.T) {
	for _, bad := range []string{"", "/etc/passwd", "../CHANGELOG.md", "a/../b", "./CHANGELOG.md", "a\\b"} {
		if isSafeRepoPath(bad) {
			t.Errorf("expected unsafe path %q to be rejected", bad)
		}
	}
	for _, good := range []string{"CHANGELOG.md", ".github/release-notes-template.md", "server.json"} {
		if !isSafeRepoPath(good) {
			t.Errorf("expected safe path %q to be accepted", good)
		}
	}

	dir := t.TempDir()
	initGitRepo(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("v1 content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "hello.txt")
	gitRun(t, dir, "commit", "-m", "init")
	gitRun(t, dir, "tag", "-a", "v1.0.0", "-m", "v1.0.0")
	// Modify working tree after tag to prove tag blob wins.
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(t.TempDir(), "out.txt")
	if err := materializeTagFile(dir, "v1.0.0", "hello.txt", outPath); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(outPath)
	if err != nil || string(got) != "v1 content\n" {
		t.Fatalf("got %q err=%v, want v1 content", string(got), err)
	}
	// Symlink output must be refused.
	linkPath := filepath.Join(t.TempDir(), "link.txt")
	if err := os.Symlink(outPath, linkPath); err != nil {
		t.Fatal(err)
	}
	if err := materializeTagFile(dir, "v1.0.0", "hello.txt", linkPath); err == nil {
		t.Fatal("expected symlink output to be refused")
	}
}

func TestValidateGitHubReleaseDoc(t *testing.T) {
	version := "v4.9.9"
	distDir := t.TempDir()
	dlDir := t.TempDir()

	var sumLines []string
	var assets []ghReleaseAsset
	writePayload := func(name string, content []byte) {
		if err := os.WriteFile(filepath.Join(distDir, name), content, 0o644); err != nil {
			t.Fatal(err)
		}
		h := sha256Hex(content)
		sumLines = append(sumLines, fmt.Sprintf("%s  %s", h, name))
		assets = append(assets, ghReleaseAsset{Name: name, State: "uploaded", Digest: "sha256:" + h})
	}
	for _, target := range canonicalReleaseTargets {
		writePayload(fmt.Sprintf("canary-%s-%s.tar.gz", version, target), []byte("std-"+target))
		writePayload(fmt.Sprintf("canary-trading-%s-%s.tar.gz", version, target), []byte("trd-"+target))
	}
	mcpb := []byte("mcpb-payload")
	writePayload(fmt.Sprintf("canary-%s.mcpb", version), mcpb)
	writePayload("canary.mcpb", mcpb)

	sumsBytes := []byte(strings.Join(sumLines, "\n") + "\n")
	ascBytes := []byte("fake-asc")
	edBytes := []byte("fake-ed")
	for name, data := range map[string][]byte{
		"SHA256SUMS":         sumsBytes,
		"SHA256SUMS.asc":     ascBytes,
		"SHA256SUMS.ed25519": edBytes,
	} {
		if err := os.WriteFile(filepath.Join(distDir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dlDir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
		assets = append(assets, ghReleaseAsset{Name: name, State: "uploaded", Digest: "sha256:" + sha256Hex(data)})
	}

	boolPtr := func(b bool) *bool { return &b }
	rel := ghReleaseDoc{
		TagName:     version,
		Name:        version,
		Body:        "expected body\n",
		Draft:       boolPtr(false),
		Prerelease:  boolPtr(false),
		PublishedAt: "2026-12-20T00:00:00Z",
		Assets:      assets,
	}
	var out bytes.Buffer
	if err := validateGitHubReleaseDoc(t.TempDir(), version, distDir, dlDir, "published", rel, "expected body\n", &out); err != nil {
		t.Fatalf("valid published release rejected: %v", err)
	}
	// Draft mode must reject published release and accept draft=true.
	if err := validateGitHubReleaseDoc(t.TempDir(), version, distDir, dlDir, "draft", rel, "expected body\n", &out); err == nil {
		t.Fatal("expected draft mode to reject draft=false")
	}
	rel.Draft = boolPtr(true)
	rel.PublishedAt = ""
	if err := validateGitHubReleaseDoc(t.TempDir(), version, distDir, dlDir, "draft", rel, "expected body\n", &out); err != nil {
		t.Fatalf("valid draft release rejected: %v", err)
	}
	// Tampered local payload must fail.
	if err := os.WriteFile(filepath.Join(distDir, "canary.mcpb"), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := validateGitHubReleaseDoc(t.TempDir(), version, distDir, dlDir, "draft", rel, "expected body\n", &out); err == nil {
		t.Fatal("expected tampered payload to fail")
	}
}

func TestVerifyEd25519Detached(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pubPath := filepath.Join(dir, "pub.pem")
	inPath := filepath.Join(dir, "SHA256SUMS")
	sigPath := filepath.Join(dir, "SHA256SUMS.ed25519")
	if err := os.WriteFile(pubPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	msg := []byte("deadbeef  canary.mcpb\n")
	if err := os.WriteFile(inPath, msg, 0o644); err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(priv, msg)
	if err := os.WriteFile(sigPath, []byte(base64.RawStdEncoding.EncodeToString(sig)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyEd25519Detached(pubPath, inPath, sigPath); err != nil {
		t.Fatalf("valid signature failed: %v", err)
	}
	if err := os.WriteFile(inPath, []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyEd25519Detached(pubPath, inPath, sigPath); err == nil {
		t.Fatal("tampered input unexpectedly verified")
	}
}

func TestRetryTransport(t *testing.T) {
	t.Setenv("RETRY_TRANSPORT_DELAYS", "0 0")
	dir := t.TempDir()
	counter := filepath.Join(dir, "count")
	script := filepath.Join(dir, "flaky.sh")
	body := fmt.Sprintf("#!/bin/sh\nc=$(cat %q 2>/dev/null || echo 0)\nc=$((c+1))\necho \"$c\" > %q\nif [ \"$c\" -lt 2 ]; then echo 'TLS handshake timeout' >&2; exit 1; fi\necho ok\n", counter, counter)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	code, err := cmdRetryTransport([]string{script}, &out, &errBuf)
	if err != nil || code != 0 || strings.TrimSpace(out.String()) != "ok" {
		t.Fatalf("flaky retry failed: code=%d err=%v out=%q errBuf=%q", code, err, out.String(), errBuf.String())
	}

	// Non-transport failure must not retry and must preserve exit code.
	fatalScript := filepath.Join(dir, "fatal.sh")
	fatalCounter := filepath.Join(dir, "fatal-count")
	fatalBody := fmt.Sprintf("#!/bin/sh\nc=$(cat %q 2>/dev/null || echo 0)\nc=$((c+1))\necho \"$c\" > %q\necho 'validation error' >&2\nexit 7\n", fatalCounter, fatalCounter)
	if err := os.WriteFile(fatalScript, []byte(fatalBody), 0o755); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code, err = cmdRetryTransport([]string{fatalScript}, &out, &errBuf)
	if err == nil || code != 7 {
		t.Fatalf("expected exit 7 without retry, got code=%d err=%v", code, err)
	}
	gotCount, _ := os.ReadFile(fatalCounter)
	if strings.TrimSpace(string(gotCount)) != "1" {
		t.Fatalf("non-transport error retried: count=%q", strings.TrimSpace(string(gotCount)))
	}
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	gitRun(t, dir, "init", "-q")
	gitRun(t, dir, "config", "user.name", "Test")
	gitRun(t, dir, "config", "user.email", "test@example.invalid")
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
}
