// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const canaryBundleManifest = `{"name":"canary","version":"5.0.1",` +
	`"repository":{"type":"git","url":"https://github.com/osauer/canary"},` +
	`"server":{"type":"binary","entry_point":"server/canary"}}`

// writeExtension installs a synthetic extension beside the Claude Desktop
// config file and returns its folder.
func writeExtension(t *testing.T, configPath, folder, manifest string) string {
	t.Helper()
	dir := filepath.Join(filepath.Dir(configPath), "Claude Extensions", folder)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestClaudeExtensionWarningRecognisesCanaryByItsManifest(t *testing.T) {
	for _, tc := range []struct {
		name, folder, manifest string
		want                   string // "" means no warning
	}{
		{"canary bundle in an unrelated folder name", "example.one", canaryBundleManifest, "(version 5.0.1)"},
		{"bundle from before the rename", "example.two", `{"name":"ibkr","version":"1.2.0","repository":{"url":"https://github.com/osauer/ibkr"},"server":{"entry_point":"server/ibkr"}}`, "(version 1.2.0)"},
		{"odd version is not echoed", "example.three", strings.Replace(canaryBundleManifest, "5.0.1", `\u001b[31mred`, 1), "Canary extension installed."},
		{"another product named canary", "canary", `{"name":"canary","version":"5.0.1","repository":{"url":"https://github.com/example/canary"},"server":{"entry_point":"server/canary"}}`, ""},
		{"another program from the same repository", "example.four", `{"name":"canary","version":"5.0.1","repository":{"url":"https://github.com/osauer/canary"},"server":{"entry_point":"dist/index.js"}}`, ""},
		{"repository is not an object", "canary", `{"name":"canary","repository":"https://github.com/osauer/canary"}`, ""},
		{"malformed manifest", "canary", `{"name":"canary"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := filepath.Join(t.TempDir(), "claude_desktop_config.json")
			writeExtension(t, config, "a.unrelated", `{"name":"Other"}`)
			writeExtension(t, config, tc.folder, tc.manifest)
			got := claudeExtensionWarning(config, "/installed/canary")
			if (got != "") != (tc.want != "") || !strings.Contains(got, tc.want) || strings.Contains(got, "\x1b") {
				t.Fatalf("warning = %q, want one containing %q", got, tc.want)
			}
		})
	}
}

func TestClaudeExtensionWarningWithoutAReadableFolder(t *testing.T) {
	config := filepath.Join(t.TempDir(), "claude_desktop_config.json")
	if got := claudeExtensionWarning(config, "/installed/canary"); got != "" {
		t.Fatalf("no extensions folder: warning = %q", got)
	}
	// A file where the folder belongs fails to list for every user, root included.
	if err := os.WriteFile(filepath.Join(filepath.Dir(config), "Claude Extensions"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := claudeExtensionWarning(config, "/installed/canary"); !strings.Contains(got, "could not check") {
		t.Fatalf("unreadable folder: warning = %q", got)
	}
}

// Setup run by the extension's own binary points Claude Desktop at that
// binary. Telling its user to remove the extension would break the entry.
func TestClaudeExtensionWarningSkipsTheRunningExtension(t *testing.T) {
	config := filepath.Join(t.TempDir(), "claude_desktop_config.json")
	dir := writeExtension(t, config, "example.one", canaryBundleManifest)
	if got := claudeExtensionWarning(config, filepath.Join(dir, "server", "bin", "canary")); got != "" {
		t.Fatalf("warning = %q", got)
	}
}

func TestSetupClaudeDesktopWarnsAndLeavesTheExtension(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("desktop setup is macOS-only")
	}
	for _, unreadable := range []bool{false, true} {
		t.Setenv("HOME", t.TempDir())
		config, err := claudeDesktopConfigPath()
		if err != nil {
			t.Fatal(err)
		}
		dir := writeExtension(t, config, "example.one", canaryBundleManifest)
		want := "Remove the extension in Claude Desktop's settings"
		if unreadable {
			parent := filepath.Dir(dir)
			if err := os.Chmod(parent, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
			want = "could not check"
			if os.Geteuid() == 0 {
				want = ""
			}
		}
		code, out := captureSetup(t)
		if code != 0 || !strings.Contains(out, "Wired Canary into") || !strings.Contains(out, want) {
			t.Fatalf("unreadable=%v: exit %d, output:\n%s", unreadable, code, out)
		}
		if strings.Index(out, want) > strings.Index(out, "Next:") {
			t.Fatalf("the warning follows the restart steps:\n%s", out)
		}
		if _, err := os.Stat(config); err != nil {
			t.Fatal(err)
		}
		if !unreadable {
			if _, err := os.Stat(filepath.Join(dir, "manifest.json")); err != nil {
				t.Fatalf("setup touched the extension: %v", err)
			}
		}
	}
}

func captureSetup(t *testing.T) (int, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	code := setupClaudeDesktop()
	os.Stdout = stdout
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return code, string(out)
}
