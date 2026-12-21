// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package agentconfig

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func repoPath(parts ...string) string {
	return filepath.Join(append([]string{"..", ".."}, parts...)...)
}

func TestProjectCodexDefaultsStayBounded(t *testing.T) {
	var cfg struct {
		SandboxMode    string `toml:"sandbox_mode"`
		ApprovalPolicy string `toml:"approval_policy"`
		Model          string `toml:"model"`
		Agents         struct {
			MaxThreads int `toml:"max_threads"`
			MaxDepth   int `toml:"max_depth"`
		} `toml:"agents"`
		MCPServers map[string]struct {
			Tools map[string]struct {
				ApprovalMode string `toml:"approval_mode"`
			} `toml:"tools"`
		} `toml:"mcp_servers"`
	}
	if _, err := toml.DecodeFile(repoPath(".codex", "config.toml"), &cfg); err != nil {
		t.Fatalf("decode project Codex config: %v", err)
	}
	if cfg.SandboxMode != "workspace-write" {
		t.Fatalf("sandbox_mode=%q, want workspace-write; host-wide access must be a bounded user choice", cfg.SandboxMode)
	}
	if cfg.ApprovalPolicy != "on-request" {
		t.Fatalf("approval_policy=%q, want on-request", cfg.ApprovalPolicy)
	}
	if cfg.Agents.MaxThreads < 1 || cfg.Agents.MaxThreads > 4 {
		t.Fatalf("agents.max_threads=%d, want 1..4", cfg.Agents.MaxThreads)
	}
	if cfg.Agents.MaxDepth != 1 {
		t.Fatalf("agents.max_depth=%d, want 1", cfg.Agents.MaxDepth)
	}
	// A pinned model holds every session on that model after a better one
	// ships; the user's own Codex setting chooses it.
	if cfg.Model != "" {
		t.Fatalf("model=%q, want no project pin", cfg.Model)
	}
	// Staging writes to TWS and needs the owner's instruction in the current
	// turn, so Codex asks before either staging tool runs.
	for _, tool := range []string{"canary_staging_order", "canary_staging"} {
		if got := cfg.MCPServers["canary"].Tools[tool].ApprovalMode; got != "prompt" {
			t.Fatalf("mcp_servers.canary.tools.%s.approval_mode=%q, want prompt", tool, got)
		}
	}
}

func TestReviewerAgentsStayReadOnly(t *testing.T) {
	// The project declares no Codex subagents; one added later reviews only.
	paths, err := filepath.Glob(repoPath(".codex", "agents", "*.toml"))
	if err != nil {
		t.Fatalf("glob reviewer agents: %v", err)
	}
	for _, path := range paths {
		var cfg struct {
			Name        string `toml:"name"`
			SandboxMode string `toml:"sandbox_mode"`
		}
		if _, err := toml.DecodeFile(path, &cfg); err != nil {
			t.Errorf("decode %s: %v", path, err)
			continue
		}
		if cfg.Name == "" || cfg.SandboxMode != "read-only" {
			t.Errorf("%s: name=%q sandbox_mode=%q, want named read-only reviewer", path, cfg.Name, cfg.SandboxMode)
		}
	}
}

func TestCodexHooksConfigIsValidJSON(t *testing.T) {
	raw, err := os.ReadFile(repoPath(".codex", "hooks.json"))
	if err != nil {
		t.Fatalf("read .codex/hooks.json: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse .codex/hooks.json: %v", err)
	}
	if len(doc) == 0 {
		t.Fatal(".codex/hooks.json must be a non-empty JSON object")
	}
}

func TestCanaryExecPolicyAndRetiredIBKRBoundaries(t *testing.T) {
	codex, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex unavailable")
	}
	rules := repoPath(".codex", "rules", "canary.rules")
	cases := []struct {
		name string
		want string
		cmd  []string
	}{
		// Retained read-only surfaces; free-form preview is an allow (tokenized
		// draft + WhatIf, never transmits).
		{"read-status", "allow", []string{"canary", "status", "--json"}},
		{"read-regime", "allow", []string{"canary", "regime", "--json"}},
		{"read-stress", "allow", []string{"canary", "stress", "--json"}},
		{"order-preview", "allow", []string{"canary", "order", "preview", "buy", "AAPL", "1", "--limit", "100", "--json"}},
		{"order-status", "allow", []string{"canary", "order", "status", "ORDER_ID", "--json"}},
		{"orders-open", "allow", []string{"canary", "orders", "open", "--json"}},
		{"retired-read-status", "unmatched", []string{"ibkr", "status", "--json"}},
		{"retired-order-preview", "unmatched", []string{"ibkr", "order", "preview", "--symbol", "AAPL", "--action", "BUY", "--quantity", "1", "--json"}},

		// Broker writes retain the current-turn prompt boundary.
		{"order-cancel", "prompt", []string{"canary", "order", "cancel", "ORDER_ID", "--json"}},
		{"order-place", "prompt", []string{"canary", "order", "place", "--preview-token", "TOKEN", "--json"}},
		{"order-modify", "prompt", []string{"canary", "order", "modify", "ORDER_ID", "--preview-token", "TOKEN", "--json"}},
		{"strategies-close", "prompt", []string{"canary", "strategies", "close", "STRAT_ID", "sha256:abc", "--json"}},
		{"strategies-add", "prompt", []string{"canary", "strategies", "add", "STRAT_ID", "sha256:abc", "--units", "1", "--json"}},
		{"opportunity-exercise", "prompt", []string{"canary", "opportunities", "exercise", "KEY", "REVISION", "--json"}},
		{"proposals-submit-bundle", "prompt", []string{"canary", "proposals", "submit-bundle", "--stdin", "--json"}},

		// Runtime settings, freeze, and limit writes remain human-only.
		{"rules-policy-set", "forbidden", []string{"canary", "rules", "policy", "set", "regime_calm.premium_budget_watch_pct=20"}},
		{"rules-policy-reset", "forbidden", []string{"canary", "rules", "policy", "reset", "--all"}},
		{"rules-policy-read", "allow", []string{"canary", "rules", "policy"}},
		{"settings-freeze", "forbidden", []string{"canary", "settings", "set", "trading.freeze=true"}},
		{"retired-settings-freeze", "forbidden", []string{"ibkr", "settings", "set", "trading.freeze=true"}},
		{"settings-limit", "forbidden", []string{"canary", "settings", "set", "trading.max_order_notional=1000"}},

		// Verification, local lifecycle, browser smoke, and release boundaries.
		{"commit-gate", "allow", []string{"make", "commit-check"}},
		{"offline-gate", "allow", []string{"make", "check"}},
		{"browser-gate", "prompt", []string{"make", "app-render-check"}},
		{"browser-script", "prompt", []string{"node", "scripts/app-browser-smoke.mjs", "--browser", "chromium", "--round4-synthetic=true"}},
		{"full-gate", "prompt", []string{"make", "test"}},
		{"live-gate", "allow", []string{"make", "restart-daemon"}},
		{"smoke", "prompt", []string{"make", "smoke"}},
		{"release", "prompt", []string{"make", "release", "RELEASE_VERSION=v2.3.1"}},
	}
	for _, tc := range cases {
		args := append([]string{"execpolicy", "check", "--rules", rules, "--"}, tc.cmd...)
		out, err := exec.Command(codex, args...).Output()
		if err != nil {
			t.Errorf("%s (%q): codex execpolicy failed: %v", tc.name, strings.Join(tc.cmd, " "), err)
			continue
		}
		var got struct {
			Decision string `json:"decision"`
		}
		if err := json.Unmarshal(out, &got); err != nil {
			t.Errorf("%s (%q): decode decision: %v: %s", tc.name, strings.Join(tc.cmd, " "), err, out)
			continue
		}
		decision := got.Decision
		if decision == "" {
			decision = "unmatched"
		}
		if decision != tc.want {
			t.Errorf("%s (%q): decision=%q, want %q", tc.name, strings.Join(tc.cmd, " "), decision, tc.want)
		}
	}
}

func TestRepoCanaryHarnessSkillIdentity(t *testing.T) {
	canonical, err := os.ReadFile(repoPath("claude-plugin", "skills", "canary", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	repoSkill, err := os.ReadFile(repoPath(".agents", "skills", "canary-harness", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(canonical), "\nname: canary\n") {
		t.Fatal("canonical installed skill must use name canary")
	}
	if !strings.Contains(string(repoSkill), "\nname: canary-harness\n") {
		t.Fatal("repo development skill must use unique name canary-harness")
	}
}
