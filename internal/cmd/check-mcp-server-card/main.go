// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Check-mcp-server-card verifies that public MCP discovery metadata
// exposes exactly the canonical runtime tools: their names, descriptions and
// input schemas. Directories and clients describe the server from the card,
// so its text is the runtime text, written by -write and never kept from an
// earlier card.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/osauer/canary/v4/internal/mcp"
)

type serverCard struct {
	ServerInfo      json.RawMessage `json:"serverInfo"`
	Authentication  json.RawMessage `json:"authentication"`
	Transports      json.RawMessage `json:"transports"`
	Requirements    json.RawMessage `json:"requirements"`
	CompatibleHosts json.RawMessage `json:"compatibleHosts"`
	Tools           []cardTool      `json:"tools"`
	Resources       json.RawMessage `json:"resources"`
	Prompts         json.RawMessage `json:"prompts"`
	Safety          json.RawMessage `json:"safety"`
	Links           json.RawMessage `json:"links"`
	Keywords        json.RawMessage `json:"keywords"`
}

type cardTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type versionOnly struct {
	Version string `json:"version"`
}

// checkServerInfoVersion holds the card's stamp to the canonical discovery
// file. -write round-trips serverInfo as opaque bytes, so no generator run
// produces this value and nothing caught it drifting until the release gate —
// which could only offer a hint naming a generator that never writes it.
// Comparing here moves the catch to every `make check`, where the edit that
// caused it is still in hand.
func checkServerInfoVersion(cardPath, canonicalPath string, serverInfo json.RawMessage) int {
	raw, err := os.ReadFile(canonicalPath)
	if err != nil {
		fail("read %s: %v", canonicalPath, err)
	}
	var want versionOnly
	if err := json.Unmarshal(raw, &want); err != nil {
		fail("parse %s: %v", canonicalPath, err)
	}
	var got versionOnly
	if err := json.Unmarshal(serverInfo, &got); err != nil {
		fail("parse %s serverInfo: %v", cardPath, err)
	}
	if want.Version == "" {
		fmt.Fprintf(os.Stderr, "mcp-server-card-check: %s: no version to track\n", canonicalPath)
		return 1
	}
	if got.Version == want.Version {
		return 0
	}
	fmt.Fprintf(os.Stderr, "mcp-server-card-check: %s: serverInfo.version is %q, but %s is %q\n",
		cardPath, got.Version, canonicalPath, want.Version)
	fmt.Fprintf(os.Stderr, "                       edit serverInfo.version in %s by hand; no generator writes it\n", cardPath)
	return 1
}

func main() {
	path := flag.String("card", "docs/.well-known/mcp/server-card.json", "server card path")
	canonical := flag.String("canonical", "docs/mcp-server.json", "canonical MCP discovery file the card's serverInfo.version must track")
	write := flag.Bool("write", false, "rewrite the card tool array from the runtime registry")
	flag.Parse()
	raw, err := os.ReadFile(*path)
	if err != nil {
		fail("read %s: %v", *path, err)
	}
	var card serverCard
	if err := json.Unmarshal(raw, &card); err != nil {
		fail("parse %s: %v", *path, err)
	}
	if *write {
		card.Tools = runtimeTools(mcp.Tools)
		body, err := json.MarshalIndent(card, "", "  ")
		if err != nil {
			fail("render %s: %v", *path, err)
		}
		body = append(body, '\n')
		if err := os.WriteFile(*path, body, 0o644); err != nil {
			fail("write %s: %v", *path, err)
		}
		return
	}
	problems := checkServerInfoVersion(*path, *canonical, card.ServerInfo)
	if tools := toolProblems(card.Tools, mcp.Tools); len(tools) > 0 {
		for _, problem := range tools {
			fmt.Fprintf(os.Stderr, "mcp-server-card-check: %s: %s\n", *path, problem)
		}
		fmt.Fprintf(os.Stderr, "                       run `make docs-regen` to rewrite the card's tools from the runtime registry\n")
		problems += len(tools)
	}
	if problems > 0 {
		os.Exit(1)
	}
}

// runtimeTools is the card's tool array: every runtime tool, in registry
// order, with the description and input schema the default profile serves.
func runtimeTools(tools []mcp.Tool) []cardTool {
	out := make([]cardTool, 0, len(tools))
	for _, tool := range tools {
		out = append(out, cardTool{Name: tool.Name, Description: tool.Description, InputSchema: tool.JSONSchema})
	}
	return out
}

// toolProblems lists every way the card's tools differ from the runtime
// registry: a duplicate, missing or unknown tool, a different description or
// a different input schema.
func toolProblems(card []cardTool, tools []mcp.Tool) []string {
	var problems []string
	actual := make(map[string]cardTool, len(card))
	for _, tool := range card {
		if _, exists := actual[tool.Name]; exists {
			problems = append(problems, fmt.Sprintf("duplicate tool %q", tool.Name))
		}
		actual[tool.Name] = tool
	}
	if len(actual) != len(tools) {
		problems = append(problems, fmt.Sprintf("has %d unique tools; runtime registry has %d", len(actual), len(tools)))
	}
	for _, tool := range tools {
		got, ok := actual[tool.Name]
		if !ok {
			problems = append(problems, fmt.Sprintf("missing runtime tool %q", tool.Name))
			continue
		}
		if got.Description != tool.Description {
			problems = append(problems, fmt.Sprintf("description for %q differs from runtime registry", tool.Name))
		}
		if !jsonEqual(got.InputSchema, tool.JSONSchema) {
			problems = append(problems, fmt.Sprintf("input schema for %q differs from runtime registry", tool.Name))
		}
		delete(actual, tool.Name)
	}
	for _, name := range slices.Sorted(maps.Keys(actual)) {
		problems = append(problems, fmt.Sprintf("advertises unknown tool %q", name))
	}
	return problems
}

func jsonEqual(a, b []byte) bool {
	var left, right any
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return false
	}
	leftJSON, _ := json.Marshal(left)
	rightJSON, _ := json.Marshal(right)
	return bytes.Equal(leftJSON, rightJSON)
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "mcp-server-card-check: "+format+"\n", args...)
	os.Exit(1)
}
