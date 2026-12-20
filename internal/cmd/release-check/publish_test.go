// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegistryServerAndVerify(t *testing.T) {
	dir := t.TempDir()
	tmpl := filepath.Join(dir, "template.json")
	mcpb := filepath.Join(dir, "canary-v4.2.0.mcpb")
	outPath := filepath.Join(dir, "server.json")

	if err := os.WriteFile(tmpl, []byte(`{"name":"io.github.osauer/canary","description":"Local IBKR MCP server","version":"4.0.0","repository":{"url":"https://github.com/osauer/canary","source":"github","id":"1234071553"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mcpb, []byte("bundle-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code, err := cmdRegistryServer([]string{"v4.2.0", tmpl, mcpb, outPath}, &out); err != nil || code != 0 {
		t.Fatalf("cmdRegistryServer failed: code=%d err=%v", code, err)
	}
	ver, expected, _, err := loadAndVerifyServerJSON(outPath, "4.2.0")
	if err != nil || ver != "4.2.0" {
		t.Fatalf("loadAndVerifyServerJSON failed: ver=%q err=%v", ver, err)
	}
	// Mismatched required version must fail.
	if _, _, _, err := loadAndVerifyServerJSON(outPath, "4.2.1"); err == nil {
		t.Fatal("expected mismatched version to fail")
	}
	// Exact registry response matches; altered response fails.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/exact":
			_ = json.NewEncoder(w).Encode(map[string]any{"server": expected})
		case "/mismatch":
			_ = json.NewEncoder(w).Encode(map[string]any{"server": map[string]any{"name": "wrong"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	if state, err := queryExactRegistryOnce(srv.Client(), srv.URL+"/exact", expected); state != "exact" || err != nil {
		t.Fatalf("expected exact match, got state=%q err=%v", state, err)
	}
	if state, _ := queryExactRegistryOnce(srv.Client(), srv.URL+"/mismatch", expected); state != "malformed" {
		t.Fatalf("expected malformed on mismatch, got %q", state)
	}
	if state, _ := queryExactRegistryOnce(srv.Client(), srv.URL+"/404", expected); state != "unavailable" {
		t.Fatalf("expected unavailable on 404, got %q", state)
	}
}

func TestRenderHomebrewFormula(t *testing.T) {
	sha := strings.Repeat("a", 64)
	sums := strings.Join([]string{
		fmt.Sprintf("%s  canary-v4.2.0-darwin-arm64.tar.gz", sha),
		fmt.Sprintf("%s  canary-v4.2.0-darwin-amd64.tar.gz", sha),
		fmt.Sprintf("%s  canary-v4.2.0-linux-arm64.tar.gz", sha),
		fmt.Sprintf("%s  canary-v4.2.0-linux-amd64.tar.gz", sha),
	}, "\n")
	formula, err := renderHomebrewFormula("v4.2.0", sums)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(formula, `version "4.2.0"`) || strings.Contains(formula, "canary-trading") && !strings.Contains(formula, "never canary-trading") {
		t.Fatalf("unexpected formula:\n%s", formula)
	}
	// Prerelease skipped when --skip-if-older is set.
	var out bytes.Buffer
	if code, err := cmdHomebrewTap([]string{"--skip-if-older", "v4.2.0-rc.1"}, &out); err != nil || code != 0 {
		t.Fatalf("expected prerelease skip, got code=%d err=%v", code, err)
	}
	// Missing asset checksum must fail.
	if _, err := renderHomebrewFormula("v4.2.0", ""); err == nil {
		t.Fatal("expected missing checksums to fail")
	}
}

func TestSelectPriorPublicRelease(t *testing.T) {
	// Concatenated pages (simulating gh api --paginate across >100 releases).
	pages := `[
		{"tag_name":"v4.0.2","draft":false,"prerelease":false},
		{"tag_name":"v4.0.1","draft":false,"prerelease":false},
		{"tag_name":"v4.0.0","draft":false,"prerelease":false}
	][
		{"tag_name":"v3.55.1","draft":false,"prerelease":false},
		{"tag_name":"v2.8.4","draft":false,"prerelease":false},
		{"tag_name":"v4.0.3-rc.1","draft":false,"prerelease":true}
	]`
	prev, line, err := selectPriorPublicRelease("v4.0.2", pages)
	if err != nil || prev != "v4.0.1" || line != "same-major" {
		t.Fatalf("v4.0.2: got prev=%q line=%q err=%v", prev, line, err)
	}
	prev, line, err = selectPriorPublicRelease("v4.0.0", pages)
	if err != nil || prev != "v3.55.1" || line != "earlier-major" {
		t.Fatalf("v4.0.0: got prev=%q line=%q err=%v", prev, line, err)
	}
	if _, _, err := selectPriorPublicRelease("v2.8.4", pages); err == nil {
		t.Fatal("expected error when no earlier release exists")
	}
}
