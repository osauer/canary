// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/osauer/canary/v4/internal/mcp"
)

// The card -write produces carries the runtime text, so the check passes on
// it, and a card whose description drifted from the runtime fails the check
// even when its names and input schemas still match.
func TestToolProblemsCatchesADriftedDescription(t *testing.T) {
	card := runtimeTools(mcp.Tools)
	if problems := toolProblems(card, mcp.Tools); len(problems) > 0 {
		t.Fatalf("the written card fails the check: %v", problems)
	}
	for i, tool := range mcp.Tools {
		if card[i].Description != tool.Description {
			t.Fatalf("the written card's %s description is not the runtime one", tool.Name)
		}
	}

	drifted := slices.Clone(card)
	drifted[0].Description = "An older text for " + drifted[0].Name + "."
	problems := toolProblems(drifted, mcp.Tools)
	want := "description for \"" + drifted[0].Name + "\" differs from runtime registry"
	if !slices.Contains(problems, want) {
		t.Fatalf("problems = %v, want %q", problems, want)
	}
}

func TestToolProblemsCatchesSchemaAndInventoryDrift(t *testing.T) {
	card := runtimeTools(mcp.Tools)
	card[0].InputSchema = json.RawMessage(`{"type":"object"}`)
	card = append(card[:1:1], card[2:]...)
	card = append(card, cardTool{Name: "canary_unknown", InputSchema: json.RawMessage(`{}`)})
	problems := strings.Join(toolProblems(card, mcp.Tools), "\n")
	for _, want := range []string{
		"input schema for \"" + mcp.Tools[0].Name + "\" differs",
		"missing runtime tool \"" + mcp.Tools[1].Name + "\"",
		"advertises unknown tool \"canary_unknown\"",
	} {
		if !strings.Contains(problems, want) {
			t.Errorf("problems do not name %q:\n%s", want, problems)
		}
	}
}
