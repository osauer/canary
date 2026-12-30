// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Each function below is one the call graph of the commands misses. What a
// decoder, a client program or another package's test needs is in use; what
// only its own package's tests call, or nobody, is dead.
func TestDeadFunctionsInUseOtherwise(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"internal/a/a.go": `package a

type Row struct{}

func (*Row) UnmarshalJSON([]byte) error { return nil }
func (*Row) Unused()                    {}

type File struct{}

func Open() (*File, error) { return nil, nil }
func (*File) Read() string { return "" }
func (*File) Reset()       {}

func Seam() bool         { return helper() }
func helper() bool       { return true }
func OwnTestOnly() bool  { return ownHelper() }
func ownHelper() bool    { return true }
func Nobody()            {}
`,
		"internal/a/a_test.go":      "package a\n\nvar _ = OwnTestOnly()\n",
		"internal/a/a_ext_test.go":  "package a_test\n\nimport \"m/internal/a\"\n\nvar _ = a.OwnTestOnly()\n",
		"internal/b/b_test.go":      "package b\n\nimport other \"m/internal/a\"\n\nvar _ = other.Seam()\n",
		"internal/b/b.go":           "package b\n\nfunc Nobody() {}\n",
		"pkg/client/client.go":      "package client\n\nimport \"m/internal/a\"\n\nfunc Do() string { f, _ := a.Open(); return f.Read() }\n",
		"internal/helper/helper.go": "package helper\n\nimport \"m/internal/a\"\n\nfunc Do() { a.Nobody() }\n",
	}
	var names []string
	for f, text := range files {
		path := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		names = append(names, f)
	}
	dead := map[string]bool{}
	for _, f := range []string{"Row.UnmarshalJSON", "Row.Unused", "Open", "File.Read", "File.Reset", "Seam", "helper", "OwnTestOnly", "ownHelper", "Nobody"} {
		dead["internal/a/a.go "+f] = true
	}
	dead["internal/b/b.go Nobody"] = true
	used, err := reachedOtherwise(root, "m", names, dead)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"internal/a/a.go Row.UnmarshalJSON": "encoding calls it by reflection",
		"internal/a/a.go Open":              "a public package serves it to client programs",
		"internal/a/a.go File.Read":         "a public package serves it to client programs",
		"internal/a/a.go Seam":              "a test of another package calls it",
		"internal/a/a.go helper":            "called by Seam, which is in use",
	}
	if !maps.Equal(used, want) {
		t.Errorf("in use = %v, want %v", used, want)
	}
}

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
	// The plugin ships no program of its own, and a bin/ folder would stop
	// Chat and Cowork from installing it: a binary there is never run.
	if got, err := runLauncher(""); err != nil || got != "path-canary:mcp" {
		t.Fatalf("a binary in the plugin folder = (%q, %v), want path-canary:mcp", got, err)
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
