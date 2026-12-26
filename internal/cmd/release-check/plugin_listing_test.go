// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The plugin bundle as committed passes, and a hook or script that names the
// manifest folder fails wherever it does so: a hooks.json command, a script
// line or a comment.
func TestPluginListingRefusesAManifestReadAnywhere(t *testing.T) {
	root := t.TempDir()
	if err := os.CopyFS(filepath.Join(root, "claude-plugin"), os.DirFS(filepath.Join("..", "..", "..", "claude-plugin"))); err != nil {
		t.Fatal(err)
	}
	privacy, err := os.ReadFile(filepath.Join("..", "..", "..", "site", "privacy", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "site", "privacy"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "site", "privacy", "index.html"), privacy, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkPluginListing(root); err != nil {
		t.Fatalf("the committed bundle: %v", err)
	}
	for _, plant := range []struct{ file, text string }{
		{"hooks/hooks.json", "\n"},
		{"hooks/session-start.sh", "\n# see .claude-plugin/plugin.json\n"},
		{"scripts/canary-mcp.sh", "\ncat \"$ROOT/.claude-plugin/plugin.json\"\n"},
	} {
		path := filepath.Join(root, "claude-plugin", plant.file)
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := plant.text
		if plant.file == "hooks/hooks.json" {
			// Keep the JSON valid: name the folder inside an existing command.
			text = strings.Replace(string(before), "${CLAUDE_PLUGIN_ROOT}/hooks/", "${CLAUDE_PLUGIN_ROOT}/.claude-plugin/../hooks/", 1)
			if text == string(before) {
				t.Fatalf("%s has no command to plant in", plant.file)
			}
		} else {
			text = string(before) + text
		}
		if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := checkPluginListing(root); err == nil || !strings.Contains(err.Error(), "reads the plugin manifest") {
			t.Fatalf("%s names the manifest folder and the check said: %v", plant.file, err)
		}
		if err := os.WriteFile(path, before, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}
