// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package agentconfig

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Claude Code reads .claude/settings.json. It is kept small on purpose:
// the broker hook, a prompt before the two staging tools, the git commands
// that would destroy another session's work, and nothing else. Broker writes are
// bounded by the daemon's own gates and the hook, not by prefix rules.

type claudeSettings struct {
	Permissions struct {
		Ask  []string `json:"ask"`
		Deny []string `json:"deny"`
	} `json:"permissions"`
	Hooks map[string][]struct {
		Matcher string `json:"matcher"`
		Hooks   []struct {
			Type    string `json:"type"`
			Command string `json:"command"`
		} `json:"hooks"`
	} `json:"hooks"`
}

func loadClaudeSettings(t *testing.T) claudeSettings {
	t.Helper()
	raw, err := os.ReadFile(repoPath(".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var s claudeSettings
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("decode .claude/settings.json: %v", err)
	}
	return s
}

// The broker hook is the one Codex runs too. Claude loads it from the
// repository, not from the published plugin, which this machine does not
// install.
func TestClaudeLoadsTheBrokerHook(t *testing.T) {
	s := loadClaudeSettings(t)
	for _, entry := range s.Hooks["PreToolUse"] {
		if entry.Matcher != "Bash" {
			continue
		}
		for _, h := range entry.Hooks {
			if h.Type == "command" && strings.Contains(h.Command, "$CLAUDE_PROJECT_DIR/claude-plugin/hooks/canary-pre-tool-use.sh") {
				// A PreToolUse hook's standard output is read as its
				// decision; the check only blocks, so none of it may reach
				// standard output.
				if !strings.HasSuffix(strings.TrimSpace(h.Command), ">&2") {
					t.Fatalf("the broker hook's standard output is not sent to standard error: %s", h.Command)
				}
				return
			}
		}
	}
	t.Fatal(".claude/settings.json has no PreToolUse Bash hook running $CLAUDE_PROJECT_DIR/claude-plugin/hooks/canary-pre-tool-use.sh")
}

// Codex runs the same check through a wrapper, which must keep the check's
// standard output away from the decision too.
func TestCodexHookSendsOutputToStderr(t *testing.T) {
	raw, err := os.ReadFile(repoPath(".codex", "hooks", "canary-pre-tool-use.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.HasPrefix(line, "exec ") && strings.Contains(line, "canary-pre-tool-use.sh") {
			if !strings.HasSuffix(strings.TrimSpace(line), ">&2") {
				t.Fatalf("the Codex hook wrapper sends the check's standard output to Codex: %s", line)
			}
			return
		}
	}
	t.Fatal(".codex/hooks/canary-pre-tool-use.sh does not exec the broker hook")
}

// Staging writes to TWS and needs the owner's instruction in the current
// turn, so Claude Code asks before either staging tool runs, as Codex does. A
// rule names the server as the host registered it: "canary" from the setup
// commands, "Canary" from the desktop extension, and the plugin's own.
func TestClaudeAsksBeforeStaging(t *testing.T) {
	s := loadClaudeSettings(t)
	for _, server := range []string{"canary", "Canary", "plugin_canary_canary"} {
		for _, tool := range []string{"canary_staging_order", "canary_staging"} {
			if rule := "mcp__" + server + "__" + tool; !slices.Contains(s.Permissions.Ask, rule) {
				t.Errorf("ask list lacks %q", rule)
			}
		}
	}
}

// Several sessions share this checkout, so a command that throws away
// uncommitted work can destroy another session's edits. `git restore` is
// left out on purpose: a deny would also refuse `git restore --staged`,
// which unstaging another session's files depends on.
func TestClaudeGuardsSharedCheckout(t *testing.T) {
	s := loadClaudeSettings(t)
	for _, d := range []string{
		"Bash(git reset --hard *)",
		"Bash(git clean *)",
		"Bash(git checkout -- *)",
		"Bash(git stash drop *)",
		"Bash(git stash clear *)",
		"Bash(git worktree remove --force *)",
	} {
		if !slices.Contains(s.Permissions.Deny, d) {
			t.Errorf("deny list lacks %q", d)
		}
	}
	for _, d := range s.Permissions.Deny {
		if strings.HasPrefix(d, "Bash(git restore") {
			t.Errorf("deny %q would also refuse git restore --staged", d)
		}
	}
}

// Claude Code loads project skills from .claude/skills only; the skills
// under .agents/skills stay invisible to it unless linked there.
func TestClaudeSeesTheRepoSkills(t *testing.T) {
	dirs, err := os.ReadDir(repoPath(".agents", "skills"))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		got, err := filepath.EvalSymlinks(repoPath(".claude", "skills", d.Name()))
		if err != nil {
			t.Errorf(".claude/skills/%s: %v", d.Name(), err)
			continue
		}
		want, err := filepath.EvalSymlinks(repoPath(".agents", "skills", d.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf(".claude/skills/%s resolves to %s, want %s", d.Name(), got, want)
		}
	}
}
