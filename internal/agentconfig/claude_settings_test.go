// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package agentconfig

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Claude Code and Codex work in the same checkout, so both must refuse the
// same commands. Codex reads .codex/rules/canary.rules; Claude reads
// .claude/settings.json. Until 2026-12-19 Claude had neither the broker hook
// nor any deny or ask rule, so every guard below held for Codex only.

type claudeSettings struct {
	Permissions struct {
		Allow []string `json:"allow"`
		Ask   []string `json:"ask"`
		Deny  []string `json:"deny"`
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

type codexRule struct {
	prefixes      []string
	decision      string
	justification string
}

var (
	ruleBlock         = regexp.MustCompile(`(?s)prefix_rule\((.*?)\n\)`)
	rulePattern       = regexp.MustCompile(`(?m)^\s*pattern = (\[.*\]),$`)
	ruleDecision      = regexp.MustCompile(`(?m)^\s*decision = "(\w+)",$`)
	ruleJustification = regexp.MustCompile(`(?m)^\s*justification = "(.*)",$`)
)

// codexRules reads every prefix_rule and expands its pattern (a JSON-shaped
// list whose elements are a word or a list of alternatives) into the
// command prefixes it matches.
func codexRules(t *testing.T) []codexRule {
	t.Helper()
	raw, err := os.ReadFile(repoPath(".codex", "rules", "canary.rules"))
	if err != nil {
		t.Fatal(err)
	}
	var rules []codexRule
	for _, block := range ruleBlock.FindAllSubmatch(raw, -1) {
		p := rulePattern.FindSubmatch(block[1])
		d := ruleDecision.FindSubmatch(block[1])
		if p == nil || d == nil {
			t.Fatalf("unparsed prefix_rule:\n%s", block[1])
		}
		var elems []any
		if err := json.Unmarshal(p[1], &elems); err != nil {
			t.Fatalf("pattern %s: %v", p[1], err)
		}
		prefixes := []string{""}
		for _, e := range elems {
			var alts []string
			switch v := e.(type) {
			case string:
				alts = []string{v}
			case []any:
				for _, a := range v {
					alts = append(alts, a.(string))
				}
			}
			var next []string
			for _, pre := range prefixes {
				for _, a := range alts {
					next = append(next, strings.TrimSpace(pre+" "+a))
				}
			}
			prefixes = next
		}
		r := codexRule{prefixes: prefixes, decision: string(d[1])}
		if j := ruleJustification.FindSubmatch(block[1]); j != nil {
			r.justification = string(j[1])
		}
		rules = append(rules, r)
	}
	if len(rules) == 0 {
		t.Fatal("no prefix_rule found in .codex/rules/canary.rules")
	}
	return rules
}

// Every Codex "forbidden" prefix is a Claude deny rule and every "prompt"
// prefix a Claude ask rule. Prompt rules that exist only because the Codex
// sandbox aborts AppKit say so in their justification; Claude runs those
// commands outside any such sandbox and needs no prompt for them. Prefixes
// with the retired ibkr spelling are left to the broker hook, which refuses
// every ibkr invocation, so the settings file carries the current name only.
// Settings writes are left to the hook too: it lets an agent set the
// registry's collection keys and refuses every other key
// (TestHookCollectionKeysMatchRegistry), which a prefix rule cannot express.
// Owner, 2026-12-19 06:00 CET: agents may set the recorder symbols again.
func TestClaudeRefusesWhatCodexRefuses(t *testing.T) {
	s := loadClaudeSettings(t)
	for _, r := range codexRules(t) {
		var have []string
		switch r.decision {
		case "forbidden":
			have = s.Permissions.Deny
		case "prompt":
			if strings.Contains(r.justification, "Codex sandbox") {
				continue
			}
			have = s.Permissions.Ask
		default:
			continue
		}
		for _, p := range r.prefixes {
			if strings.HasPrefix(p, "ibkr ") || strings.HasPrefix(p, "canary settings ") {
				continue
			}
			if want := "Bash(" + p + " *)"; !slices.Contains(have, want) {
				t.Errorf("Codex %s %q, but Claude's %s list lacks %q", r.decision, p, claudeList(r.decision), want)
			}
		}
	}
}

func claudeList(decision string) string {
	if decision == "forbidden" {
		return "deny"
	}
	return "ask"
}

// The broker hook refuses command shapes no prefix rule can express (an
// order verb inside a pipeline, a write while trading is off). Claude loads
// it from the repository, not from the published plugin, which the owner's
// machine does not install.
func TestClaudeLoadsTheBrokerHook(t *testing.T) {
	s := loadClaudeSettings(t)
	for _, entry := range s.Hooks["PreToolUse"] {
		if entry.Matcher != "Bash" {
			continue
		}
		for _, h := range entry.Hooks {
			if h.Type == "command" && strings.Contains(h.Command, "$CLAUDE_PROJECT_DIR/hooks/canary-pre-tool-use.sh") {
				return
			}
		}
	}
	t.Fatal(".claude/settings.json has no PreToolUse Bash hook running $CLAUDE_PROJECT_DIR/hooks/canary-pre-tool-use.sh")
}

// Several sessions share this checkout, so a command that throws away
// uncommitted work can destroy another session's edits; pushing is the
// owner's call (engineering standard, Git and shared checkouts), and the
// files that hold these guards change only with the owner watching.
// `git restore` is left out on purpose: a deny would also refuse
// `git restore --staged`, which unstaging another session's files depends
// on.
func TestClaudeGuardsSharedCheckout(t *testing.T) {
	s := loadClaudeSettings(t)
	deny := []string{
		"Bash(git reset --hard *)",
		"Bash(git clean *)",
		"Bash(git checkout -- *)",
		"Bash(git stash drop *)",
		"Bash(git stash clear *)",
		"Bash(git worktree remove --force *)",
	}
	ask := []string{
		"Bash(git push *)",
		"Edit(/.claude/settings.json)",
		"Edit(/hooks/**)",
		"Edit(/.codex/rules/**)",
	}
	for _, d := range deny {
		if !slices.Contains(s.Permissions.Deny, d) {
			t.Errorf("deny list lacks %q", d)
		}
	}
	for _, a := range ask {
		if !slices.Contains(s.Permissions.Ask, a) {
			t.Errorf("ask list lacks %q", a)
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
		link := repoPath(".claude", "skills", d.Name())
		got, err := filepath.EvalSymlinks(link)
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
