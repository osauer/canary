// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var headingIDs = regexp.MustCompile(`<h[1-6]\b[^>]*\bid="([^"]+)"`)

func renderSite(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if _, err := run(root, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAnchorsMatchRenderedHeadings(t *testing.T) {
	site := renderSite(t)
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for source, output := range map[string]string{
		"docs/start/updating.md":      "docs/start/updating.html",
		"docs/start/comparison.md":    "docs/start/comparison.html",
		"docs/internals/go-client.md": "docs/internals/go-client.html",
	} {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(source)))
		if err != nil {
			t.Fatal(err)
		}
		ids, err := pageHeadingIDs(data)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) == 0 {
			t.Fatalf("%s: -anchors listed no headings", source)
		}
		raw, err := os.ReadFile(filepath.Join(site, filepath.FromSlash(output)))
		if err != nil {
			t.Fatal(err)
		}
		rendered := map[string]bool{}
		for _, match := range headingIDs.FindAllStringSubmatch(string(raw), -1) {
			rendered[match[1]] = true
		}
		for _, id := range ids {
			if !rendered[id] {
				t.Errorf("%s: -anchors lists %q, which %s does not carry", source, id, output)
			}
		}
	}
}

func TestRetiredLandingURLsRedirect(t *testing.T) {
	site := renderSite(t)
	for path, wantTarget := range map[string]string{
		"interactive-brokers-mcp-server/index.html":     "../docs/start/hosts.html",
		"claude-desktop-interactive-brokers/index.html": "../docs/start/hosts.html",
		"connect-claude-to-ibkr/index.html":             "../docs/start/hosts.html",
		"ibkr-mcp/index.html":                           "../docs/start/hosts.html",
		"read-only-mcp-server/index.html":               "../docs/start/hosts.html",
		"best-ibkr-mcp-server-claude-code/index.html":   "../docs/start/hosts.html",
		"portfolio-review-with-claude-ibkr/index.html":  "../docs/start/first-session.html",
		"canary-vs-ibkr-mcp-connector/index.html":       "../docs/start/comparison.html",
		"go-interactive-brokers-tws-api/index.html":     "../docs/internals/go-client.html",
	} {
		raw, err := os.ReadFile(filepath.Join(site, filepath.FromSlash(path)))
		if err != nil {
			t.Fatalf("missing redirect stub %s: %v", path, err)
		}
		if !strings.Contains(string(raw), `url=`+wantTarget) {
			t.Errorf("%s does not redirect to %s:\n%s", path, wantTarget, string(raw))
		}
	}
}

func TestCheckPagesLinks(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(`<a href="/canary/ok.html">ok</a>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ok.html"), []byte(`<p>ok</p>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkPagesLinks(dir); err != nil {
		t.Fatalf("clean fixture failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.html"), []byte(`<a href="https://osauer.dev/canary/missing.html">x</a>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkPagesLinks(dir); err == nil || !strings.Contains(err.Error(), "missing.html") {
		t.Fatalf("expected missing link error, got %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "broken.html")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "retired.html"), []byte(`<a href="https://osauer.dev/ibkr/">old</a>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkPagesLinks(dir); err == nil || !strings.Contains(err.Error(), "/ibkr") {
		t.Fatalf("expected retired /ibkr error, got %v", err)
	}
}
