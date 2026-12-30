// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package agentguard

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/cli"
)

// AgentCommandTier classifies how an agent session meets each command or
// subcommand in cli.Catalog().
type AgentCommandTier string

const (
	TierReadAllow      AgentCommandTier = "read-allow"
	TierLocalLifecycle AgentCommandTier = "local-lifecycle"
	TierLocalPrompt    AgentCommandTier = "local-prompt"
	TierStagingPrompt  AgentCommandTier = "staging-prompt"
	TierBrokerPrompt   AgentCommandTier = "broker-prompt"
	TierHumanForbidden AgentCommandTier = "human-forbidden"
)

// ClassifyCatalogCommand maps every top-level command or "noun subcommand"
// from cli.Catalog() to its canonical agent policy tier.
func ClassifyCatalogCommand(noun, sub string, guard cli.GuardClass) (AgentCommandTier, error) {
	key := noun
	if sub != "" {
		key = noun + " " + sub
	}
	switch key {
	case "rules policy set", "rules policy reset",
		"settings set",
		"policy capital-event", "policy correct-peak", "policy override", "policy reset-drawdown",
		"recon dismiss",
		"opportunities reconcile-exercise":
		return TierHumanForbidden, nil
	case "staging on", "staging off", "staging clear", "staging order", "staging roll":
		return TierStagingPrompt, nil
	case "order place", "order modify", "order cancel", "order tws-cancel", "order tws-modify",
		"proposals submit", "proposals submit-bundle", "proposals reduce", "proposals queue",
		"proposals request-stop", "proposals ignore",
		"strategies open", "strategies close", "strategies reduce", "strategies add",
		"opportunities exercise", "opportunities ignore":
		return TierBrokerPrompt, nil
	case "restart", "stop", "update", "app restart",
		"app", "app pair", "app serve", "app push-test",
		"profile", "profile cpu", "profile heap",
		"mcp", "daemon", "setup", "setup claude-desktop", "setup app", "setup reporting",
		"locks", "locks lock", "locks unlock",
		"watchlist", "watchlist add", "watchlist remove", "watchlist replace",
		"policy default", "policy ensure",
		"proposals veto":
		return TierLocalLifecycle, nil
	case "app devices prune":
		return TierLocalPrompt, nil
	case "version":
		return TierReadAllow, nil
	}
	if guard == cli.GuardReadOnly {
		return TierReadAllow, nil
	}
	return "", fmt.Errorf("unclassified CLI command %q (guard=%s)", key, guard)
}

// ClaudeReadAllowPatterns derives the exact Claude Code `permissions.allow`
// and SKILL.md `allowed-tools` Bash patterns from cli.Catalog().
// Commands that carry write subcommands emit explicit read-only subcommand
// patterns. `rules` and `app devices` emit exact ones, because a write stands
// below the same words: `Bash(canary rules*)` would allow `canary rules policy
// set|reset`, and `Bash(canary app devices*)` would allow `prune`.
func ClaudeReadAllowPatterns() ([]string, error) {
	var out []string
	for _, spec := range cli.Catalog() {
		if spec.Name == "rules" {
			out = append(out,
				"Bash(canary rules)",
				"Bash(canary rules --json)",
				"Bash(canary rules --all --json)",
				"Bash(canary rules history*)",
				"Bash(canary rules policy)",
				"Bash(canary rules policy --json)",
			)
			continue
		}
		if len(spec.Subcommands) == 0 {
			tier, err := ClassifyCatalogCommand(spec.Name, "", spec.Guard)
			if err != nil {
				return nil, err
			}
			if tier == TierReadAllow {
				out = append(out, fmt.Sprintf("Bash(canary %s*)", spec.Name))
			}
			continue
		}

		// If every subcommand is read-only and top-level is read-only, a single
		// top-level pattern covers both bare and subcommand forms — except
		// `add`, where `add plan*` / read subcommands stay explicit for clarity.
		allRead := spec.Guard == cli.GuardReadOnly
		for _, sub := range spec.Subcommands {
			tier, err := ClassifyCatalogCommand(spec.Name, sub.Name, sub.Guard)
			if err != nil {
				return nil, err
			}
			if tier != TierReadAllow {
				allRead = false
			}
		}
		if allRead && spec.Name != "add" && spec.Name != "data" && spec.Name != "lending" && spec.Name != "reporting" && spec.Name != "short-interest" && spec.Name != "trading" && spec.Name != "orders" {
			out = append(out, fmt.Sprintf("Bash(canary %s*)", spec.Name))
			continue
		}
		for _, sub := range spec.Subcommands {
			tier, err := ClassifyCatalogCommand(spec.Name, sub.Name, sub.Guard)
			if err != nil {
				return nil, err
			}
			if tier != TierReadAllow {
				continue
			}
			// Keep WhatIf broker previews outside auto-allow so users stay aware
			// when a preview calls the broker, matching existing skill posture.
			if (spec.Name == "order" || spec.Name == "proposals" || spec.Name == "opportunities") &&
				(sub.Name == "preview" || sub.Name == "prepare" || sub.Name == "prepare-bundle") {
				continue
			}
			if spec.Name == "app" && sub.Name == "devices" {
				out = append(out, "Bash(canary app devices)", "Bash(canary app devices --json)")
				continue
			}
			out = append(out, fmt.Sprintf("Bash(canary %s %s*)", spec.Name, sub.Name))
		}
	}
	return out, nil
}

// ClaudeDenyPatterns returns the human-only write commands that Claude Code
// permissions.deny refuses unconditionally.
func ClaudeDenyPatterns() ([]string, error) {
	var out []string
	for _, spec := range cli.Catalog() {
		for _, sub := range spec.Subcommands {
			tier, err := ClassifyCatalogCommand(spec.Name, sub.Name, sub.Guard)
			if err != nil {
				return nil, err
			}
			if tier == TierHumanForbidden {
				out = append(out, fmt.Sprintf("Bash(canary %s %s*)", spec.Name, sub.Name))
			}
		}
	}
	out = append(out,
		"Bash(canary daemon purge*)",
		"Bash(canary daemon reset*)",
		"Bash(canary daemon wipe*)",
	)
	return out, nil
}

// RenderClaudeExampleSettings renders examples/canary.settings.json from cli.Catalog().
func RenderClaudeExampleSettings() ([]byte, error) {
	allow, err := ClaudeReadAllowPatterns()
	if err != nil {
		return nil, err
	}
	deny, err := ClaudeDenyPatterns()
	if err != nil {
		return nil, err
	}
	doc := struct {
		Permissions struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
		} `json:"permissions"`
	}{}
	doc.Permissions.Allow = allow
	doc.Permissions.Deny = deny
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// RewriteSkillAllowedTools replaces the `allowed-tools:` YAML list in SKILL.md
// with the catalog-derived ClaudeReadAllowPatterns().
func RewriteSkillAllowedTools(skillMD []byte) ([]byte, error) {
	allow, err := ClaudeReadAllowPatterns()
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(skillMD), "\n")
	start, end := -1, -1
	for i, line := range lines {
		if line == "allowed-tools:" {
			start = i
			continue
		}
		if start >= 0 {
			if strings.HasPrefix(line, "  - ") {
				continue
			}
			end = i
			break
		}
	}
	if start < 0 || end < 0 {
		return nil, fmt.Errorf("SKILL.md missing allowed-tools frontmatter block")
	}
	var out []string
	out = append(out, lines[:start+1]...)
	for _, pat := range allow {
		out = append(out, "  - "+pat)
	}
	out = append(out, lines[end:]...)
	return []byte(strings.Join(out, "\n")), nil
}

// RenderCodexRules generates .codex/rules/canary.rules from cli.Catalog() plus
// the project workflow rules (make, browser smoke, pkill).
func RenderCodexRules() ([]byte, error) {
	// Derive every allow/prompt/forbidden list from cli.Catalog() so adding a
	// CLI subcommand cannot drift out of .codex/rules/canary.rules.
	var readTop []string
	var allReadFamilies []string
	byNounTier := map[string]map[AgentCommandTier][]string{}
	addNounTier := func(noun string, tier AgentCommandTier, sub string) {
		if byNounTier[noun] == nil {
			byNounTier[noun] = map[AgentCommandTier][]string{}
		}
		byNounTier[noun][tier] = append(byNounTier[noun][tier], sub)
	}
	explicitReadFamily := map[string]bool{
		"rules":   true,
		"orders":  true,
		"trading": true,
	}

	for _, spec := range cli.Catalog() {
		if len(spec.Subcommands) == 0 {
			tier, err := ClassifyCatalogCommand(spec.Name, "", spec.Guard)
			if err != nil {
				return nil, err
			}
			if tier == TierReadAllow {
				readTop = append(readTop, spec.Name)
			}
			continue
		}
		allRead := spec.Guard == cli.GuardReadOnly
		for _, sub := range spec.Subcommands {
			tier, err := ClassifyCatalogCommand(spec.Name, sub.Name, sub.Guard)
			if err != nil {
				return nil, err
			}
			addNounTier(spec.Name, tier, sub.Name)
			if tier != TierReadAllow {
				allRead = false
			}
		}
		if allRead && !explicitReadFamily[spec.Name] {
			allReadFamilies = append(allReadFamilies, spec.Name)
		}
	}
	slices.Sort(readTop)
	slices.Sort(allReadFamilies)

	subs := func(noun string, tier AgentCommandTier, exclude ...string) []string {
		var out []string
		for _, s := range byNounTier[noun][tier] {
			if slices.Contains(exclude, s) {
				continue
			}
			out = append(out, s)
		}
		return out
	}

	var sb strings.Builder
	sb.WriteString(`# Generated by internal/cmd/docgen/agent-policy. Do not edit by hand — run make docs-regen.
# Project execpolicy rules for Canary work.
#
# ` + "`canary`" + ` is the only callable executable. Retired ` + "`ibkr`" + ` spellings appear
# only in prompt/forbidden anti-bypass rules.
# Daemon authorization is the broker-write boundary; the project hook adds
# earlier, best-effort rejection for command shapes prefix rules cannot express.

`)
	fmt.Fprintf(&sb, `prefix_rule(
    pattern = ["canary", [%s]],
    decision = "allow",
    justification = "Retained read-only Canary account, position, technical, regime, stress, brief and research commands are routine project work.",
    match = [
        "canary status --json",
        "canary technical AAPL --json",
    ],
)
`, quoteStarlarkList(readTop))

	sb.WriteString(`
# The rulebook reads are routine. ` + "`canary rules policy set|reset`" + ` edits the
# owner's policy file and is forbidden below in every order a prefix can
# spell: the CLI finds both words after any flags. Longer reorderings reach
# the CLI, which refuses the edit from any origin but an interactive terminal.
prefix_rule(
    pattern = ["canary", "rules"],
    decision = "allow",
    justification = "Rulebook verdicts, history and the policy in force are read-only views.",
    match = [
        "canary rules --json",
        "canary rules policy",
        "canary rules policy --json",
        "canary rules history --json",
    ],
)

`)
	fmt.Fprintf(&sb, `prefix_rule(
    pattern = ["canary", [%s]],
    decision = "allow",
    justification = "Read-only market, portfolio, statement, lending, and research surfaces.",
    match = [
        "canary data health --json",
        "canary reporting status --json",
    ],
)

prefix_rule(
    pattern = ["canary", "order", "status"],
    decision = "allow",
    justification = "Order status is a non-submitting lifecycle view.",
    match = [
        "canary order status --json",
    ],
)

prefix_rule(
    pattern = ["canary", "orders", [%s]],
    decision = "allow",
    justification = "Open/history order commands are read-only journal surfaces.",
    match = [
        "canary orders open --json",
        "canary orders history --since 2026-06-18 --until 2026-06-19 --json",
    ],
)

prefix_rule(
    pattern = ["canary", "trading", "status"],
    decision = "allow",
    justification = "Trading status reports local capability and acknowledgements without placing orders.",
    match = [
        "canary trading status --json",
    ],
)

prefix_rule(
    pattern = ["canary", "policy", [%s]],
    decision = "allow",
    justification = "Risk-constitution read view; every policy write verb (capital-event, override, reset-drawdown, correct-peak) is a separate human-only subcommand outside this rule.",
    match = [
        "canary policy show --json",
        "canary policy show --explain",
    ],
)

prefix_rule(
    pattern = ["canary", "recon", [%s]],
    decision = "allow",
    justification = "Post-trade reconciliation read views over retained local statements; dismiss is a human-only governance verb outside this rule.",
    match = [
        "canary recon show --json",
        "canary recon backtest --json",
    ],
)

prefix_rule(
    pattern = ["canary", "settings", "show"],
    decision = "allow",
    justification = "Runtime settings show is read-only.",
    match = [
        "canary settings show --json",
    ],
)

prefix_rule(
    pattern = ["canary", "proposals", [%s]],
    decision = "allow",
    justification = "Protection proposal discovery and preview do not submit broker orders.",
    match = [
        "canary proposals refresh --json",
        "canary proposals preview --key abc --revision sha256:abc --json",
    ],
)

prefix_rule(
    pattern = [["ibkr", "canary"], "proposals", [%s]],
    decision = "prompt",
    justification = "Proposal submit/submit-bundle/reduce may reach broker writes, and ignore/request-stop mutate local decision state; require a current-turn user decision.",
    match = [
        "ibkr proposals submit --key abc --revision sha256:abc --json",
        "ibkr proposals reduce AAPL --percent 25 --submit --json",
        "canary proposals submit --key abc --revision sha256:abc --json",
        "canary proposals submit-bundle --stdin --json",
        "canary proposals reduce AAPL --percent 25 --submit --json",
        "canary proposals request-stop AAPL --json",
    ],
)

prefix_rule(
    pattern = ["canary", "order", "preview"],
    decision = "allow",
    justification = "Order preview mints a tokenized draft and runs the broker WhatIf; it never transmits, and a token is not submit eligibility.",
    match = [
        "canary order preview buy AAPL 1 --limit 100 --json",
    ],
)

prefix_rule(
    pattern = [["ibkr", "canary"], "order", [%s]],
    decision = "prompt",
    justification = "Broker writes require an explicit transaction-specific current-turn instruction in addition to hook and daemon gates.",
    match = [
        "ibkr order cancel ORDER_ID --json",
        "canary order cancel ORDER_ID --json",
        "canary order place --preview-token TOKEN --json",
        "canary order modify ORDER_ID --preview-token TOKEN --json",
        "canary order tws-cancel 123 --json",
    ],
)

prefix_rule(
    pattern = ["canary", "strategies", [%s]],
    decision = "allow",
    justification = "Strategy grouping and spread review are read-only views.",
    match = [
        "canary strategies list --json",
    ],
)

prefix_rule(
    pattern = [["ibkr", "canary"], "strategies", [%s]],
    decision = "prompt",
    justification = "Strategy open/close/reduce/add previews a combo order and with --submit places it; require a current-turn user decision.",
    match = [
        "canary strategies open --units 1 --limit 6.05 --submit --json",
        "canary strategies close STRAT_ID sha256:abc --json",
        "canary strategies reduce STRAT_ID sha256:abc --units 1 --submit --json",
        "canary strategies add STRAT_ID sha256:abc --units 1 --submit --json",
    ],
)

prefix_rule(
    pattern = ["canary", "opportunities", [%s]],
    decision = "allow",
    justification = "Opportunity discovery and preview do not submit broker orders.",
    match = [
        "canary opportunities status --json",
        "canary opportunities preview KEY REVISION --json",
    ],
)

prefix_rule(
    pattern = [["ibkr", "canary"], "opportunities", [%s]],
    decision = "prompt",
    justification = "Exercise reaches a broker write and ignore mutates local decision state; require a current-turn user decision.",
    match = [
        "ibkr opportunities exercise KEY REVISION --json",
        "canary opportunities exercise KEY REVISION --json",
    ],
)

prefix_rule(
    pattern = ["canary", "staging", "status"],
    decision = "allow",
    justification = "Staging status is a read-only view.",
    match = [
        "canary staging status --json",
    ],
)

prefix_rule(
    pattern = ["canary", "staging", [%s]],
    decision = "prompt",
    justification = "Staging writes an untransmitted line to TWS or switches staging; it needs the owner's instruction in the current turn (AGENTS.md, Authority).",
    match = [
        "canary staging off --json",
        "canary staging order buy SYNTH 10 --limit 100",
    ],
)
`,
		quoteStarlarkList(allReadFamilies),
		quoteStarlarkList(subs("orders", TierReadAllow)),
		quoteStarlarkList(subs("policy", TierReadAllow)),
		quoteStarlarkList(subs("recon", TierReadAllow)),
		quoteStarlarkList(subs("proposals", TierReadAllow)),
		quoteStarlarkList(subs("proposals", TierBrokerPrompt, "queue")),
		quoteStarlarkList(subs("order", TierBrokerPrompt)),
		quoteStarlarkList(subs("strategies", TierReadAllow)),
		quoteStarlarkList(subs("strategies", TierBrokerPrompt)),
		quoteStarlarkList(subs("opportunities", TierReadAllow)),
		quoteStarlarkList(subs("opportunities", TierBrokerPrompt)),
		quoteStarlarkList(subs("staging", TierStagingPrompt)),
	)

	sb.WriteString(`
prefix_rule(
    pattern = ["canary", "app", "devices", "prune"],
    decision = "prompt",
    justification = "Pruning revokes paired phone grants on the local app host; require a current-turn user decision.",
    match = [
        "canary app devices prune --keep-days 30 --json",
    ],
)
`)

	policyForbidden := subs("policy", TierHumanForbidden)
	slices.Sort(policyForbidden)

	sb.WriteString(`
prefix_rule(
    pattern = ["canary", "restart"],
    decision = "allow",
    justification = "The repo requires a CLI restart after installing daemon/CLI changes.",
    match = [
        "canary restart --timeout 15s",
        "canary restart --timeout 15s --json",
    ],
)

prefix_rule(
    pattern = ["make", ["help", "commit-check", "check", "app-check", "docs-check", "docs-regen"]],
    decision = "allow",
    justification = "Offline verification commands that do not launch macOS browser processes.",
    match = [
        "make help",
        "make commit-check",
        "make check",
        "make docs-check",
    ],
)

prefix_rule(
    pattern = ["make", ["test", "app-refresh-smoke", "app-smoke", "app-smoke-read-only", "app-render-check"]],
    decision = "prompt",
    justification = "These targets launch a macOS browser and must run outside the Codex sandbox, where AppKit otherwise aborts the process.",
    match = [
        "make test",
        "make app-refresh-smoke APP_SMOKE_BROWSER=webkit",
        "make app-smoke-read-only APP_SMOKE_BROWSER=webkit",
        "make app-render-check",
    ],
)

prefix_rule(
    pattern = ["make", "app-refresh"],
    decision = "prompt",
    justification = "App refresh restarts the owner's phone-paired app host on port 8765 and prints a pairing URL; it needs the owner's pairing authorisation (AGENTS.md, Previews and the app).",
    match = [
        "make app-refresh",
    ],
)

prefix_rule(
    pattern = ["node", ["scripts/app-browser-smoke.mjs"]],
    decision = "prompt",
    justification = "This script launches a macOS browser and must run outside the Codex sandbox, where AppKit otherwise aborts the process.",
    match = [
        "node scripts/app-browser-smoke.mjs --browser chromium --round4-synthetic=true",
    ],
)

prefix_rule(
    pattern = ["make", ["install", "restart-daemon"]],
    decision = "allow",
    justification = "Installing and restarting the local daemon after a green gate is standing-authorised owner work; the target skips the bounce when the binary is unchanged and the broker hook still gates every command it runs.",
    match = [
        "make install",
        "make restart-daemon",
    ],
)

prefix_rule(
    pattern = ["make", ["smoke", "smoke-fast"]],
    decision = "prompt",
    justification = "Live-gateway smoke targets reach the owner's live gateway and need a current-turn human decision.",
    match = [
        "make smoke",
        "make smoke-fast",
    ],
)

prefix_rule(
    pattern = ["make", "release"],
    decision = "prompt",
    justification = "The canonical release target tags, pushes, and publishes; require an exact version and current-turn release authority.",
    match = [
        "make release RELEASE_VERSION=v2.3.1",
    ],
)

prefix_rule(
    pattern = [["ibkr", "canary"], "rules", "policy", ["set", "reset"]],
    decision = "forbidden",
    justification = "Rulebook limits are the owner's policy; agents read them with canary rules policy and never edit them.",
    match = [
        "canary rules policy set regime_calm.premium_budget_watch_pct=20",
        "canary rules policy reset --all",
    ],
)

prefix_rule(
    pattern = [["ibkr", "canary"], "rules", ["--file", "-file"]],
    decision = "forbidden",
    justification = "Rulebook limits are the owner's policy; the CLI finds the edit verb after any flags.",
    match = [
        "canary rules --file x policy set modes.winner_trim=off",
    ],
)

prefix_rule(
    pattern = [["ibkr", "canary"], "rules", ["--all", "-all"], "policy"],
    decision = "forbidden",
    justification = "Rulebook limits are the owner's policy; the CLI finds the edit verb after any flags.",
    match = [
        "canary rules --all policy reset",
    ],
)

prefix_rule(
    pattern = [["ibkr", "canary"], "rules", "policy", ["--file", "-file", "--all", "-all"]],
    decision = "forbidden",
    justification = "Rulebook limits are the owner's policy; the CLI finds the edit verb after any flags.",
    match = [
        "canary rules policy --all reset",
        "canary rules policy --file x set modes.winner_trim=off",
    ],
)

prefix_rule(
    pattern = [["ibkr", "canary"], "rules", ["--json", "-json"], "policy", ["set", "reset", "--file", "-file", "--all", "-all"]],
    decision = "forbidden",
    justification = "Rulebook limits are the owner's policy; the CLI finds the edit verb after any flags.",
    match = [
        "canary rules --json policy set modes.winner_trim=off",
    ],
)

prefix_rule(
    pattern = [["ibkr", "canary"], "rules", "policy", ["--json", "-json"], ["set", "reset"]],
    decision = "forbidden",
    justification = "Rulebook limits are the owner's policy; the CLI finds the edit verb after any flags.",
    match = [
        "canary rules policy --json set modes.winner_trim=off",
    ],
)

prefix_rule(
    pattern = [["ibkr", "canary"], "settings", "set"],
    decision = "forbidden",
    justification = "Runtime settings, freeze, and trading-limit changes are human-only in agent sessions.",
    match = [
        "ibkr settings set trading.freeze=true",
        "canary settings set trading.freeze=true",
        "canary settings set trading.max_order_notional=1000",
    ],
)

prefix_rule(
    pattern = [["ibkr", "canary"], "settings", ["--json", "-json"], "set"],
    decision = "forbidden",
    justification = "Runtime settings, freeze, and trading-limit changes are human-only in agent sessions.",
    match = [
        "canary settings --json set trading.freeze=true",
        "canary settings -json set features.stock_protection.enabled=false",
    ],
)

prefix_rule(
    pattern = ["canary", "proposals", "queue"],
    decision = "prompt",
    justification = "A queued authorisation lets Canary send an order in a later window; arming needs the owner's signed credential.",
    match = [
        "canary proposals queue arm --stdin --json",
    ],
)

`)
	fmt.Fprintf(&sb, `prefix_rule(
    pattern = ["canary", "policy", [%s]],
    decision = "forbidden",
    justification = "Policy writes are the owner's, run from an interactive terminal; the daemon refuses them from other origins.",
    match = [
        "canary policy override --control KEY --reason S --hours 1",
        "canary policy reset-drawdown --reason S",
    ],
)
`, quoteStarlarkList(policyForbidden))

	sb.WriteString(`
prefix_rule(
    pattern = ["canary", "recon", "dismiss"],
    decision = "forbidden",
    justification = "Dismissing a reconciliation line is a human-only governance act from an interactive terminal.",
    match = [
        "canary recon dismiss --line ID --reason S",
    ],
)

prefix_rule(
    pattern = ["canary", "opportunities", "reconcile-exercise"],
    decision = "forbidden",
    justification = "Attesting that an exercise is fully resolved is a human-only act from an interactive terminal.",
    match = [
        "canary opportunities reconcile-exercise REF 1 --evidence E --confirm-complete",
    ],
)

prefix_rule(
    pattern = [["ibkr", "canary"], "daemon", ["purge", "reset", "wipe"]],
    decision = "forbidden",
    justification = "Destructive daemon maintenance is human-only in agent sessions.",
    match = [
        "ibkr daemon wipe",
        "canary daemon wipe",
    ],
)

prefix_rule(
    pattern = ["pkill", "-f"],
    decision = "prompt",
    justification = "Use 'canary restart --timeout 15s' for normal daemon restarts; pkill is only for broken/stuck daemon recovery. Retired ibkr process matching remains anti-bypass cleanup detection.",
    match = [
        "pkill -f ibkr daemon",
        "pkill -f 'ibkr daemon'",
        "pkill -f canary daemon",
        "pkill -f 'canary daemon'",
    ],
)
`)
	return []byte(sb.String()), nil
}

func quoteStarlarkList(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = `"` + s + `"`
	}
	return strings.Join(quoted, ", ")
}
