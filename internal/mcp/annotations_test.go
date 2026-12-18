// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"testing"
)

// MCP hosts and Anthropic's directory scan read the tools/list annotations.
// destructiveHint defaults to true when it is absent, so a tool that is not
// read-only must say explicitly whether it destroys anything. None of
// Canary's do: staging adds an untransmitted line in TWS that only the user
// transmits or deletes, the staging switch is reversible, and the reporting
// setup opens a local page.
func TestToolsListStatesDestructiveHintOnEveryWritingTool(t *testing.T) {
	server := NewServer(nil, "test")
	var out bytes.Buffer
	server.out = bufio.NewWriter(&out)
	server.handleToolsList(json.RawMessage(`1`))
	if err := server.out.Flush(); err != nil {
		t.Fatal(err)
	}
	var response struct {
		Result struct {
			Tools []struct {
				Name        string                     `json:"name"`
				Annotations map[string]json.RawMessage `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"canary_reporting_setup": false,
		"canary_staging_order":   false,
		"canary_staging":         false,
	}
	seen := map[string]bool{}
	for _, tool := range response.Result.Tools {
		readOnly := string(tool.Annotations["readOnlyHint"])
		destructive, stated := tool.Annotations["destructiveHint"]
		switch readOnly {
		case "true":
			if stated {
				t.Errorf("%s is read-only and must not carry destructiveHint (%s)", tool.Name, destructive)
			}
		case "false":
			seen[tool.Name] = true
			if !stated {
				t.Errorf("%s is not read-only and leaves destructiveHint to the host's default of true", tool.Name)
				continue
			}
			wantDestructive, known := want[tool.Name]
			if !known {
				t.Errorf("%s is a new writing tool; decide its destructiveHint here", tool.Name)
				continue
			}
			if got := string(destructive); got != boolJSON(wantDestructive) {
				t.Errorf("%s destructiveHint = %s, want %v", tool.Name, got, wantDestructive)
			}
		default:
			t.Errorf("%s readOnlyHint = %q, want true or false", tool.Name, readOnly)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("%s is missing from tools/list or marked read-only", name)
		}
	}
}

func boolJSON(v bool) string {
	if v {
		return "true"
	}
	return "false"
}
