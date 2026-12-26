// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseDeadcodeAllowlist(t *testing.T) {
	raw := "# comment\ninternal/foo.go Bar # inline reason\n\n  internal/baz.go Qux  \n"
	got := parseDeadcodeAllowlist(raw)
	if len(got) != 2 || !got["internal/foo.go Bar"] || !got["internal/baz.go Qux"] {
		t.Fatalf("unexpected allowlist: %v", got)
	}
}

func TestCollectTradingIndependentTests(t *testing.T) {
	dir := t.TempDir()
	write := func(name, src string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("pure_test.go", "package daemon\n\nfunc TestPureMath(t *testing.T) {}\nfunc TestMain(m *testing.M) {}\n")
	write("tagged_test.go", "//go:build trading\n\npackage daemon\n\nfunc TestTagged(t *testing.T) {}\n")
	write("order_test.go", "package daemon\n\nfunc TestOrderFlow(t *testing.T) { _ = handleOrderPlace }\n")

	got, err := collectTradingIndependentTests(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"TestPureMath"}) {
		t.Fatalf("got %v, want [TestPureMath]", got)
	}
}

func TestValidatePlainFrontmatter(t *testing.T) {
	valid := "---\nname: canary\ndescription: >\n  Multi-line block\n  allowed here.\nallowed-tools:\n  - Read\n---\n# Body\n"
	if err := validatePlainFrontmatter(valid); err != nil {
		t.Fatalf("valid frontmatter failed: %v", err)
	}
	invalid := "---\nname: canary\n  continued plain scalar\n---\n"
	if err := validatePlainFrontmatter(invalid); err == nil {
		t.Fatal("expected plain scalar continuation to fail")
	}
}

func TestCanaryMCPLauncherScript(t *testing.T) {
	root, err := repoTopLevel()
	if err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(root, "claude-plugin/scripts/canary-mcp.sh")
	tmp := t.TempDir()

	makeBin := func(rel, id string) string {
		full := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\nprintf '%s:%s\\n' '" + id + "' \"${1:-}\"\n"
		if err := os.WriteFile(full, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return full
	}

	runLauncher := func(canaryBin string) (string, error) {
		cmd := exec.Command("bash", launcher)
		cmd.Env = []string{
			"HOME=" + filepath.Join(tmp, "home"),
			"PATH=" + filepath.Join(tmp, "path") + ":/usr/bin:/bin",
			"CLAUDE_PLUGIN_ROOT=" + filepath.Join(tmp, "plugin"),
			"CANARY_BIN=" + canaryBin,
		}
		b, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(b)), err
	}

	overrideBin := makeBin("override/canary", "CANARY_BIN")
	bundledBin := makeBin("plugin/bin/canary", "bundled-canary")
	pathBin := makeBin("path/canary", "path-canary")

	if got, err := runLauncher(overrideBin); err != nil || got != "CANARY_BIN:mcp" {
		t.Fatalf("CANARY_BIN precedence = (%q, %v), want CANARY_BIN:mcp", got, err)
	}
	if got, err := runLauncher(""); err != nil || got != "bundled-canary:mcp" {
		t.Fatalf("bundled precedence = (%q, %v), want bundled-canary:mcp", got, err)
	}
	_ = os.Remove(bundledBin)
	if got, err := runLauncher(""); err != nil || got != "path-canary:mcp" {
		t.Fatalf("PATH precedence = (%q, %v), want path-canary:mcp", got, err)
	}
	_ = os.Remove(pathBin)

	// Legacy `ibkr` executables must never be invoked as fallbacks.
	_ = makeBin("override/ibkr", "IBKR_BIN")
	_ = makeBin("plugin/bin/ibkr", "bundled-ibkr")
	_ = makeBin("path/ibkr", "path-ibkr")
	out, err := runLauncher("")
	if err == nil {
		t.Fatalf("expected missing canary to fail even when legacy ibkr binaries exist, got %q", out)
	}
	for _, want := range []string{
		"Canary Claude Code plugin could not find an executable canary binary.",
		"https://osauer.dev/canary/docs/start/install.html",
		`make install GO_TAGS=""`,
		"CANARY_BIN=/absolute/path/to/canary",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing expected diagnostic %q in:\n%s", want, out)
		}
	}
	for _, forbid := range []string{"IBKR_BIN", "/bin/ibkr"} {
		if strings.Contains(out, forbid) {
			t.Errorf("retained legacy fallback %q in:\n%s", forbid, out)
		}
	}
}
