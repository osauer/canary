// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDecideLatest(t *testing.T) {
	listing := strings.Join([]string{
		"v4.0.2\tfalse\tfalse",
		"v4.1.0-rc.1\tfalse\ttrue",
		"v5.0.0\ttrue\tfalse",
		"v3.57.1\tfalse\tfalse",
	}, "\n")

	for _, tc := range []struct {
		ver     string
		want    bool
		wantErr bool
	}{
		{"v4.0.2", true, false},
		{"v4.0.3", true, false},
		{"v4.0.10", true, false},
		{"v4.0.1", false, false},
		{"v3.57.2", false, false},
		{"v2.8.5", false, false},
	} {
		got, err := decideLatest(tc.ver, listing)
		if (err != nil) != tc.wantErr {
			t.Fatalf("decideLatest(%s) err=%v, wantErr=%v", tc.ver, err, tc.wantErr)
		}
		if got != tc.want {
			t.Errorf("decideLatest(%s) = %v, want %v", tc.ver, got, tc.want)
		}
	}
	if _, err := decideLatest("v4.0.3", "v4.0.0\ttrue\tfalse\n"); err == nil {
		t.Error("expected error when no published stable release exists")
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"latest", "v4.1.0-rc.1"}, &out, &errOut); code != 0 || strings.TrimSpace(out.String()) != "false" {
		t.Errorf("prerelease latest = (%d, %q, %q), want (0, false)", code, out.String(), errOut.String())
	}
}

func TestCheckMajor(t *testing.T) {
	dir := t.TempDir()
	gomod := filepath.Join(dir, "go.mod")
	if err := os.WriteFile(gomod, []byte("module github.com/osauer/canary/v5\n\ngo 1.27.5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkMajor("v5.0.0", gomod); err != nil {
		t.Errorf("v5.0.0 against /v5 failed: %v", err)
	}
	if err := checkMajor("v4.0.3", gomod); err == nil {
		t.Error("v4.0.3 against /v5 unexpectedly passed")
	}
	if err := checkMajor("v6.0.0", gomod); err == nil {
		t.Error("v6.0.0 against /v5 unexpectedly passed")
	}
}

func TestIsCanonicalOrigin(t *testing.T) {
	for _, ok := range []string{
		"https://github.com/osauer/canary",
		"https://github.com/osauer/canary.git",
		"git@github.com:osauer/canary.git",
		"ssh://git@github.com/osauer/canary.git",
	} {
		if !isCanonicalOrigin(ok) {
			t.Errorf("expected canonical: %s", ok)
		}
	}
	for _, bad := range []string{
		"https://github.com/someone/canary.git",
		"https://github.com/osauer/ibkr.git",
	} {
		if isCanonicalOrigin(bad) {
			t.Errorf("expected non-canonical: %s", bad)
		}
	}
}

func TestCheckPayloadInventory(t *testing.T) {
	dist := t.TempDir()
	ver := "v4.0.2"
	var sumLines []string
	for _, target := range canonicalReleaseTargets {
		for _, prefix := range []string{"canary-", "canary-trading-"} {
			name := prefix + ver + "-" + target + ".tar.gz"
			if err := os.WriteFile(filepath.Join(dist, name), []byte("ok"), 0o644); err != nil {
				t.Fatal(err)
			}
			sumLines = append(sumLines, "deadbeef  "+name)
		}
	}
	for _, name := range []string{"canary-" + ver + ".mcpb", "canary.mcpb"} {
		if err := os.WriteFile(filepath.Join(dist, name), []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
		sumLines = append(sumLines, "deadbeef  "+name)
	}
	if err := os.WriteFile(filepath.Join(dist, "SHA256SUMS"), []byte(strings.Join(sumLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, sig := range []string{"SHA256SUMS.asc", "SHA256SUMS.ed25519"} {
		if err := os.WriteFile(filepath.Join(dist, sig), []byte("sig"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkPayloadInventory(ver, dist); err != nil {
		t.Fatalf("valid inventory failed: %v", err)
	}
	if err := os.Remove(filepath.Join(dist, "canary.mcpb")); err != nil {
		t.Fatal(err)
	}
	if err := checkPayloadInventory(ver, dist); err == nil {
		t.Error("missing payload unexpectedly passed")
	}
}

func TestCheckChangelogEntry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "CHANGELOG.md")
	valid := canonicalChangelogPreamble + "\n\n## v4.0.3 — 2026-12-20 20:00 CET\n\n### What's new\n\n- This release could not wait: safety.\n- Cleaner release checks.\n\n### Changed\n\n- Consolidated scripts.\n"
	if err := os.WriteFile(path, []byte(valid), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkChangelogEntry(path, "v4.0.3", false, "2026-12-20"); err != nil {
		t.Fatalf("valid changelog failed: %v", err)
	}
	if err := checkChangelogEntry(path, "v4.0.3", false, "2026-12-21"); err == nil {
		t.Error("stale date unexpectedly passed")
	}
	if err := checkChangelogEntry(path, "v4.0.3", true, "2026-12-21"); err != nil {
		t.Errorf("historical mode rejected past date: %v", err)
	}
	dup := valid + "\n### Changed\n\n- Repeated.\n"
	if err := os.WriteFile(path, []byte(dup), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkChangelogEntry(path, "v4.0.3", false, "2026-12-20"); err == nil {
		t.Error("duplicate section heading unexpectedly passed")
	}
}

func TestCheckSiteSync(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"site/.well-known/mcp", ".github/ISSUE_TEMPLATE"} {
		if err := os.MkdirAll(filepath.Join(root, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(rel, body string) {
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("site/mcp-server.json", `{"version": "4.0.3"}`)
	write("site/.well-known/mcp/server-card.json", `{"serverInfo": {"version": "4.0.3"}}`)
	write(".github/ISSUE_TEMPLATE/bug_report.yml", `placeholder: "v4.0.3"`)
	var out bytes.Buffer
	if err := checkSiteSync(root, "v4.0.3", &out); err != nil {
		t.Fatalf("valid patch site-sync failed: %v", err)
	}
	write("site/.well-known/mcp/server-card.json", `{"serverInfo": {"version": "4.0.2"}}`)
	if err := checkSiteSync(root, "v4.0.3", &out); err == nil {
		t.Error("stale server-card unexpectedly passed")
	}
}

func TestParseGitHubReleaseState(t *testing.T) {
	if s, err := parseGitHubReleaseState("HTTP/2.0 200 OK\r\nContent-Type: application/json\r\n\r\n{}", true); err != nil || s != "existing" {
		t.Errorf("200 -> (%q, %v)", s, err)
	}
	if s, err := parseGitHubReleaseState("HTTP/2.0 404 Not Found\r\n\r\n{}", false); err != nil || s != "absent" {
		t.Errorf("404 -> (%q, %v)", s, err)
	}
	if _, err := parseGitHubReleaseState("HTTP/2.0 500 Internal Server Error\r\n\r\n", false); err == nil {
		t.Error("500 unexpectedly passed")
	}
}

func TestCheckManifestLocksteps(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		"claude-plugin/.claude-plugin",
		"claude-plugin/hooks",
		"packaging/npm/canary-mcp",
	} {
		if err := os.MkdirAll(filepath.Join(root, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(rel, body string) string {
		p := filepath.Join(root, rel)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	pluginPath := write("claude-plugin/.claude-plugin/plugin.json", `{"name":"canary","version":"4.3.1"}`)
	write("server.json", `{"version":"4.3.1","description":"Read-only IBKR market and portfolio desk."}`)
	write("packaging/npm/canary-mcp/package.json", `{"name":"@osauer/canary-mcp","version":"4.3.1"}`)
	write("claude-plugin/hooks/session-start.sh", "#!/usr/bin/env bash\nplugin_semver=\"4.3.0\"\n")

	if err := checkPluginVersion(pluginPath, "v4.3.1"); err != nil {
		t.Fatalf("checkPluginVersion valid: %v", err)
	}
	if err := checkPluginVersion(pluginPath, "v4.3.2"); err == nil {
		t.Error("checkPluginVersion mismatched version unexpectedly passed")
	}
	symlink := filepath.Join(root, "plugin-link.json")
	if err := os.Symlink(pluginPath, symlink); err != nil {
		t.Fatal(err)
	}
	if err := checkPluginVersion(symlink, "v4.3.1"); err == nil {
		t.Error("checkPluginVersion symlink unexpectedly passed")
	}

	if err := checkRegistryVersion(root); err != nil {
		t.Fatalf("checkRegistryVersion valid: %v", err)
	}
	write("server.json", `{"version":"4.3.1","description":"`+strings.Repeat("x", 101)+`"}`)
	if err := checkRegistryVersion(root); err == nil {
		t.Error("checkRegistryVersion >100 char description unexpectedly passed")
	}
	write("server.json", `{"version":"4.3.0","description":"ok"}`)
	if err := checkRegistryVersion(root); err == nil {
		t.Error("checkRegistryVersion version skew unexpectedly passed")
	}

	if err := checkHookVersion(root); err != nil {
		t.Fatalf("checkHookVersion valid: %v", err)
	}
	write("claude-plugin/hooks/session-start.sh", "#!/usr/bin/env bash\nplugin_semver=\"4.2.0\"\n")
	if err := checkHookVersion(root); err == nil {
		t.Error("checkHookVersion major.minor skew unexpectedly passed")
	}
	write("claude-plugin/hooks/session-start.sh", "#!/usr/bin/env bash\nplugin_semver=\"4.3.0\"\nplugin_semver=\"4.3.1\"\n")
	if err := checkHookVersion(root); err == nil {
		t.Error("checkHookVersion duplicate assignment unexpectedly passed")
	}

	if err := checkNPMVersion(root); err != nil {
		t.Fatalf("checkNPMVersion valid: %v", err)
	}
	write("packaging/npm/canary-mcp/package.json", `{"name":"@osauer/canary-mcp","version":"4.3.0"}`)
	if err := checkNPMVersion(root); err == nil {
		t.Error("checkNPMVersion skew unexpectedly passed")
	}
}

func TestCheckSourceImportGroups(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
		ok   bool
	}{
		{
			name: "canonical std third-party canary",
			src:  "package p\n\nimport (\n\t\"fmt\"\n\n\t\"github.com/BurntSushi/toml\"\n\n\t\"github.com/osauer/canary/v5/internal/rpc\"\n)\n",
			ok:   true,
		},
		{
			name: "trailing blank side-effect group allowed",
			src:  "package p\n\nimport (\n\t\"fmt\"\n\n\t\"github.com/osauer/canary/v5/internal/rpc\"\n\n\t// Driver registration.\n\t_ \"modernc.org/sqlite\"\n)\n",
			ok:   true,
		},
		{
			name: "mixed third-party and canary rejected",
			src:  "package p\n\nimport (\n\t\"fmt\"\n\n\t\"github.com/BurntSushi/toml\"\n\t\"github.com/osauer/canary/v5/internal/rpc\"\n)\n",
			ok:   false,
		},
		{
			name: "split std group rejected",
			src:  "package p\n\nimport (\n\t\"context\"\n\n\t\"fmt\"\n)\n",
			ok:   false,
		},
		{
			name: "inverted group order rejected",
			src:  "package p\n\nimport (\n\t\"github.com/BurntSushi/toml\"\n\n\t\"fmt\"\n)\n",
			ok:   false,
		},
	} {
		reason, err := checkSourceImportGroups("sample.go", []byte(tc.src))
		if err != nil {
			t.Fatalf("%s: unexpected parse error: %v", tc.name, err)
		}
		if gotOK := reason == ""; gotOK != tc.ok {
			t.Errorf("%s: ok=%v (reason=%q), want %v", tc.name, gotOK, reason, tc.ok)
		}
	}
}
