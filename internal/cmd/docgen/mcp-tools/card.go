// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/osauer/canary/v5/internal/mcp"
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

type cardToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    bool   `json:"readOnlyHint"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
}

type cardTool struct {
	Name        string              `json:"name"`
	Description string              `json:"description"`
	InputSchema json.RawMessage     `json:"inputSchema"`
	Annotations cardToolAnnotations `json:"annotations"`
}

func cardAnnotationsFor(tool mcp.Tool) cardToolAnnotations {
	readOnly := true
	if tool.ReadOnlyHint != nil {
		readOnly = *tool.ReadOnlyHint
	}
	var destructive *bool
	if !readOnly {
		destructive = tool.DestructiveHint
	}
	return cardToolAnnotations{
		Title:           tool.Title,
		ReadOnlyHint:    readOnly,
		DestructiveHint: destructive,
	}
}

type versionOnly struct {
	Version string `json:"version"`
}

func runServerCard(cardPath, canonicalPath string, write bool) error {
	raw, err := os.ReadFile(cardPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", cardPath, err)
	}
	var card serverCard
	if err := json.Unmarshal(raw, &card); err != nil {
		return fmt.Errorf("parse %s: %w", cardPath, err)
	}
	if write {
		card.Tools = make([]cardTool, 0, len(mcp.Tools))
		for _, tool := range mcp.Tools {
			card.Tools = append(card.Tools, cardTool{
				Name:        tool.Name,
				Description: tool.Description,
				InputSchema: tool.JSONSchema,
				Annotations: cardAnnotationsFor(tool),
			})
		}
		body, err := json.MarshalIndent(card, "", "  ")
		if err != nil {
			return fmt.Errorf("render %s: %w", cardPath, err)
		}
		body = append(body, '\n')
		return os.WriteFile(cardPath, body, 0o644)
	}

	var errs []string
	canonRaw, err := os.ReadFile(canonicalPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", canonicalPath, err)
	}
	var want, got versionOnly
	if err := json.Unmarshal(canonRaw, &want); err != nil {
		return fmt.Errorf("parse %s: %w", canonicalPath, err)
	}
	if err := json.Unmarshal(card.ServerInfo, &got); err != nil {
		return fmt.Errorf("parse %s serverInfo: %w", cardPath, err)
	}
	if want.Version == "" {
		errs = append(errs, fmt.Sprintf("%s: no version to track", canonicalPath))
	} else if got.Version != want.Version {
		errs = append(errs, fmt.Sprintf("%s: serverInfo.version is %q, but %s is %q", cardPath, got.Version, canonicalPath, want.Version))
	}
	for _, problem := range cardToolProblems(card.Tools, mcp.Tools) {
		errs = append(errs, fmt.Sprintf("%s: %s", cardPath, problem))
	}
	if len(errs) > 0 {
		for _, msg := range errs {
			fmt.Fprintf(os.Stderr, "mcp-server-card-check: %s\n", msg)
		}
		return fmt.Errorf("%d server-card problem(s) found (run `make docs-regen`)", len(errs))
	}
	return nil
}

func cardToolProblems(card []cardTool, tools []mcp.Tool) []string {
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
		if !cardJSONEqual(got.InputSchema, tool.JSONSchema) {
			problems = append(problems, fmt.Sprintf("input schema for %q differs from runtime registry", tool.Name))
		}
		wantAnn := cardAnnotationsFor(tool)
		gotDestructive := got.Annotations.DestructiveHint != nil && *got.Annotations.DestructiveHint
		wantDestructive := wantAnn.DestructiveHint != nil && *wantAnn.DestructiveHint
		if got.Annotations.Title != wantAnn.Title ||
			got.Annotations.ReadOnlyHint != wantAnn.ReadOnlyHint ||
			(got.Annotations.DestructiveHint == nil) != (wantAnn.DestructiveHint == nil) ||
			gotDestructive != wantDestructive {
			problems = append(problems, fmt.Sprintf("annotations for %q differ from runtime registry", tool.Name))
		}
		delete(actual, tool.Name)
	}
	for _, name := range slices.Sorted(maps.Keys(actual)) {
		problems = append(problems, fmt.Sprintf("advertises unknown tool %q", name))
	}
	return problems
}

func cardJSONEqual(a, b []byte) bool {
	var left, right any
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return false
	}
	leftJSON, _ := json.Marshal(left)
	rightJSON, _ := json.Marshal(right)
	return bytes.Equal(leftJSON, rightJSON)
}
