// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const stampTestToday = "2031-02-03"

// stampTree copies the files the stamp command reads out of this repository,
// so a stamp that moves or changes shape fails here and not at a release. The
// stamps are then set to v7.3.4, with the hook and the page at 7.3.0.
func stampTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, rel := range []string{
		pluginManifestPath, "server.json", "packaging/npm/canary-mcp/package.json",
		"site/mcp-server.json", "site/.well-known/mcp/server-card.json",
		".github/ISSUE_TEMPLATE/bug_report.yml", sessionHookPath, landingPagePath, "site/llms.txt",
	} {
		src := filepath.Join("..", "..", "..", rel)
		raw, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(src)
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, raw, info.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module github.com/osauer/canary/v7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"v7.3.0", "v7.3.4"} {
		if err := stampVersion(root, version, "2030-01-01", io.Discard); err != nil {
			t.Fatalf("stamp %s: %v", version, err)
		}
	}
	return root
}

func readTree(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		tree[filepath.ToSlash(rel)] = info.Mode().String() + "\n" + string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// changedLines lists the lines that differ, by file. Every stamp replaces text
// inside a line, so a different line count is a formatting change.
func changedLines(t *testing.T, before, after map[string]string) map[string][]string {
	t.Helper()
	if !slices.Equal(slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after))) {
		t.Fatal("stamping added or removed a file")
	}
	changed := map[string][]string{}
	for rel, text := range before {
		was, is := strings.Split(text, "\n"), strings.Split(after[rel], "\n")
		if len(was) != len(is) {
			t.Fatalf("%s: %d lines became %d", rel, len(was), len(is))
		}
		for i := range was {
			if was[i] != is[i] {
				changed[rel] = append(changed[rel], strings.TrimSpace(is[i]))
			}
		}
	}
	return changed
}

func checkStampGates(t *testing.T, root, version string) {
	t.Helper()
	for name, err := range map[string]error{
		"plugin-version":   checkPluginVersion(filepath.Join(root, pluginManifestPath), version),
		"registry-version": checkRegistryVersion(root),
		"npm-version":      checkNPMVersion(root),
		"hook-version":     checkHookVersion(root),
		"site-sync":        checkSiteSync(root, version, io.Discard),
	} {
		if err != nil {
			t.Errorf("%s after stamping %s: %v", name, version, err)
		}
	}
}

func TestStampSatisfiesTheReleaseGates(t *testing.T) {
	everyRelease := func(plain string) map[string][]string {
		return map[string][]string{
			pluginManifestPath:                      {`"version": "` + plain + `",`},
			"server.json":                           {`"version": "` + plain + `",`},
			"packaging/npm/canary-mcp/package.json": {`"version": "` + plain + `",`},
			"site/mcp-server.json":                  {`"version": "` + plain + `",`},
			"site/.well-known/mcp/server-card.json": {`"version": "` + plain + `",`},
			".github/ISSUE_TEMPLATE/bug_report.yml": {`placeholder: "v` + plain + `"`},
		}
	}
	minor := everyRelease("7.4.0")
	minor[sessionHookPath] = []string{`plugin_semver="7.4.0"`}
	minor[landingPagePath] = []string{`"softwareVersion": "7.4.0",`, `"dateModified": "` + stampTestToday + `",`}

	for _, tc := range []struct {
		version string
		want    map[string][]string
	}{
		{"v7.3.5", everyRelease("7.3.5")}, // a patch leaves the hook and the page alone
		{"v7.4.0", minor},
	} {
		t.Run(tc.version, func(t *testing.T) {
			root := stampTree(t)
			before := readTree(t, root)
			var out bytes.Buffer
			if err := stampVersion(root, tc.version, stampTestToday, &out); err != nil {
				t.Fatal(err)
			}
			after := readTree(t, root)
			if got := changedLines(t, before, after); !maps.EqualFunc(got, tc.want, slices.Equal) {
				t.Errorf("changed lines:\n%v\nwant:\n%v", got, tc.want)
			}
			for _, hand := range []string{"CHANGELOG.md", "site/llms.txt"} {
				if !strings.Contains(out.String(), hand) {
					t.Errorf("the output does not say %s is still by hand:\n%s", hand, &out)
				}
			}
			if _, edited := tc.want[sessionHookPath]; strings.Contains(out.String(), "a code edit") != edited {
				t.Errorf("hook edited = %v, but the output says:\n%s", edited, &out)
			}

			// A second run, on a later day, changes nothing.
			if err := stampVersion(root, tc.version, "2031-02-04", io.Discard); err != nil {
				t.Fatal(err)
			}
			if got := changedLines(t, after, readTree(t, root)); len(got) != 0 {
				t.Errorf("a second run changed %v", got)
			}

			// For a non-patch release the site gate also wants the paragraph
			// written and the tree committed.
			if !isPatchRelease(tc.version) {
				if err := os.WriteFile(filepath.Join(root, "site", "llms.txt"), []byte("Version 7.4 is made up.\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				for _, args := range [][]string{
					{"init", "-q"},
					{"add", "."},
					{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "t"},
				} {
					if out, err := execCmd(root, "git", args...); err != nil {
						t.Fatalf("git %v: %v\n%s", args, err, out)
					}
				}
			}
			checkStampGates(t, root, tc.version)
		})
	}
}

func TestStampRefusesAndWritesNothing(t *testing.T) {
	replace := func(rel, old, text string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			path := filepath.Join(root, rel)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), old) {
				t.Fatalf("%s has no %q to break", rel, old)
			}
			if err := os.WriteFile(path, []byte(strings.Replace(string(raw), old, text, 1)), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name, version, wantErr string
		breakIt                func(*testing.T, string)
	}{
		{"stamp missing from the last file", "v7.4.0", landingPagePath, replace(landingPagePath, `"softwareVersion"`, `"softwareRelease"`)},
		{"date missing", "v7.4.0", landingPagePath, replace(landingPagePath, `"dateModified"`, `"dateChanged"`)},
		{"hook assigned twice", "v7.4.0", sessionHookPath, replace(sessionHookPath, `plugin_semver="7.3.0"`, "plugin_semver=\"7.3.0\"\nplugin_semver=\"7.3.0\"")},
		{"two versions in a manifest", "v7.3.5", "server.json", replace("server.json", `"version": "7.3.4",`, `"version": "7.3.4", "extra": {"version": "7.3.4"},`)},
		{"version belongs to another object", "v7.3.5", "server.json", replace("server.json", `"version": "7.3.4",`, `"extra": {"version": "7.3.4"},`)},
		{"placeholder missing", "v7.3.5", "bug_report.yml", replace(".github/ISSUE_TEMPLATE/bug_report.yml", `placeholder: "v7.3.4"`, `placeholder: ""`)},
		{"file missing", "v7.3.5", "server-card.json", func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, "site", ".well-known", "mcp", "server-card.json")); err != nil {
				t.Fatal(err)
			}
		}},
		// The manifests before it are already written when this one fails.
		{"directory not writable", "v7.4.0", "write site/mcp-server.json", func(t *testing.T, root string) {
			if os.Geteuid() == 0 {
				t.Skip("root writes anywhere")
			}
			dir := filepath.Join(root, "site")
			if err := os.Chmod(dir, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		}},
		{"another major", "v8.0.0", "module", nil},
		{"git describe output", "v7.3.4-12-gabcdef0", "without a suffix", nil},
		{"no v", "7.3.5", "vX.Y.Z", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := stampTree(t)
			if tc.breakIt != nil {
				tc.breakIt(t, root)
			}
			before := readTree(t, root)
			err := stampVersion(root, tc.version, stampTestToday, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want one naming %q", err, tc.wantErr)
			}
			if !maps.Equal(before, readTree(t, root)) {
				t.Error("a refused stamp changed the tree")
			}
		})
	}
}
