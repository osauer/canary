// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Agent-policy generates or verifies Canary's agent policy artifacts from
// internal/cli.Catalog():
//   - .codex/rules/canary.rules
//   - examples/canary.settings.json
//   - allowed-tools frontmatter in claude-plugin/skills/canary/SKILL.md
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"

	"github.com/osauer/canary/v5/internal/agentguard"
)

func main() {
	check := flag.Bool("check", false, "verify checked-in policy artifacts match the catalog without writing")
	flag.Parse()

	settingsWant, err := agentguard.RenderClaudeExampleSettings()
	if err != nil {
		fatal(err)
	}
	rulesWant, err := agentguard.RenderCodexRules()
	if err != nil {
		fatal(err)
	}
	skillPath := "claude-plugin/skills/canary/SKILL.md"
	skillCur, err := os.ReadFile(skillPath)
	if err != nil {
		fatal(err)
	}
	skillWant, err := agentguard.RewriteSkillAllowedTools(skillCur)
	if err != nil {
		fatal(err)
	}

	targets := []struct {
		path string
		want []byte
	}{
		{"examples/canary.settings.json", settingsWant},
		{".codex/rules/canary.rules", rulesWant},
		{skillPath, skillWant},
	}

	if *check {
		drift := false
		for _, t := range targets {
			got, err := os.ReadFile(t.path)
			if err != nil {
				fmt.Fprintf(os.Stderr, "agent-policy: read %s: %v\n", t.path, err)
				drift = true
				continue
			}
			if !bytes.Equal(got, t.want) {
				fmt.Fprintf(os.Stderr, "agent-policy: %s is out of date; run `make docs-regen`\n", t.path)
				drift = true
			}
		}
		if drift {
			os.Exit(1)
		}
		return
	}

	for _, t := range targets {
		if err := os.WriteFile(t.path, t.want, 0o644); err != nil {
			fatal(fmt.Errorf("write %s: %w", t.path, err))
		}
	}
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "agent-policy: %v\n", err)
	os.Exit(1)
}
