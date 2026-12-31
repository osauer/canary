// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package agentconfig

import (
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/agentguard"
	"github.com/osauer/canary/v5/internal/cli"
)

// hookExempt names the confirm-class commands the Claude hook lets through
// while trading is not write-ready, with the reason. Every other
// confirm-class command reaches the broker and must be refused there. The
// hook and the Codex rules are hand-written lists; this test ties them to the
// catalogue, so a confirm-class command added later fails here until someone
// decides how agents meet it.
var hookExempt = map[string]string{
	"app devices prune":                "revokes idle phone grants on the local app host and reaches no broker: the skill does not pre-approve it, so Claude Code asks, and the Codex rules prompt",
	"opportunities reconcile-exercise": "human terminal only: the CLI refuses every other origin",
	"policy capital-event":             "human terminal only: the daemon accepts policy writes from human origins only",
	"policy correct-peak":              "human terminal only: the daemon accepts policy writes from human origins only",
	"policy override":                  "human terminal only: the daemon accepts policy writes from human origins only",
	"policy reset-drawdown":            "human terminal only: the daemon accepts policy writes from human origins only",
	"recon dismiss":                    "human terminal only: a governance act the daemon takes from human origins only",
	"proposals queue":                  "arming needs the owner's device-signed credential; the other verbs prepare, list or withdraw",
	"proposals reduce":                 "previews unless --submit, which the hook checks as a broker write",
}

// localLifecycle names confirm-class commands that manage the local
// processes and reach no broker. Neither guard constrains them: restarting
// and updating the local service is routine agent work.
var localLifecycle = map[string]bool{"app restart": true, "restart": true, "stop": true, "update": true}

// hookStaging names broker-facing commands that need no write-ready trading
// route (staging ships in every build and transmits nothing): the hook lets
// them through when run directly and refuses them inside shell composition,
// like every broker write.
var hookStaging = map[string]bool{"staging clear": true, "staging off": true, "staging on": true, "staging order": true, "staging roll": true}

// ownerPolicyWrites are writes the catalogue cannot list, because they sit a
// level below its subcommands: `canary rules policy set|reset` edits the
// Rulebook policy file in the CLI process. The CLI refuses them from any
// origin but an interactive terminal; the hook refuses them whatever the
// trading status, and Codex forbids them, in every order the CLI accepts.
var ownerPolicyWrites = []string{
	"canary rules policy set modes.winner_trim=off",
	"canary rules policy reset --all",
	"canary rules policy --all reset",
	"canary rules policy --json set modes.winner_trim=off",
	"canary rules policy --file x set modes.winner_trim=off",
	"canary rules --json policy set modes.winner_trim=off",
	"canary rules --file x policy set modes.winner_trim=off",
	"canary rules --all policy reset",
}

func confirmCommands() []string {
	var out []string
	for _, spec := range cli.Catalog() {
		subs := 0
		for _, sub := range spec.Subcommands {
			if sub.Guard == cli.GuardConfirm {
				out = append(out, spec.Name+" "+sub.Name)
				subs++
			}
		}
		if spec.Guard == cli.GuardConfirm && len(spec.Subcommands) == 0 {
			out = append(out, spec.Name)
		}
	}
	slices.Sort(out)
	return out
}

// runHook feeds one Bash command line directly into the agentguard policy
// engine (the exact engine invoked by canary-pre-tool-use.sh) with a synthetic
// non-write-ready trading status, and reports whether the hook refused it.
// End-to-end shell wrapper wiring is covered by scripts/canary-pre-tool-use_test.sh.
func runHook(t *testing.T, status, line string) bool {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"tool_name":  "Bash",
		"tool_input": map[string]string{"command": line},
	})
	if err != nil {
		t.Fatal(err)
	}
	dec := agentguard.InspectPayload(payload, func() ([]byte, error) {
		return []byte(status), nil
	})
	return !dec.Allow
}

func TestConfirmCommandsAreGuardedForAgents(t *testing.T) {
	const status = `{"mode":"paper","account":"DU0000000","gateway_port":7497,"can_write":false,"blocked":true,"write_blockers":[{"code":"trading_disabled"}]}`

	commands := confirmCommands()
	for _, c := range commands {
		_, exempt := hookExempt[c]
		exempt = exempt || localLifecycle[c]
		staging := hookStaging[c]
		if exempt && staging {
			t.Errorf("%q is listed both as exempt and as staging", c)
			continue
		}
		// The CLI finds a subcommand after any flags, so the guard must too:
		// "canary <cmd> --json <sub>" runs the same verb.
		lines := []string{"canary " + c + " X1"}
		if noun, verb, ok := strings.Cut(c, " "); ok {
			lines = append(lines, "canary "+noun+" --json "+verb+" X1", "canary "+noun+" --timeout 5s "+verb+" X1")
		}
		for _, line := range lines {
			switch {
			case staging:
				if runHook(t, status, line) {
					t.Errorf("staging command %q is refused when run directly", line)
				}
				if !runHook(t, status, line+" && true") {
					t.Errorf("staging command %q passes the hook inside shell composition", line)
				}
			case !exempt:
				if !runHook(t, status, line) {
					t.Errorf("confirm-class command %q passes the hook while trading is not write-ready: guard it, or list it in hookExempt with the reason", line)
				}
			}
		}
	}
	for _, line := range ownerPolicyWrites {
		if !runHook(t, status, line) {
			t.Errorf("Rulebook policy edit %q passes the hook", line)
		}
	}
	for c := range hookExempt {
		if !slices.Contains(commands, c) {
			t.Errorf("hookExempt names %q, which is not a confirm-class command", c)
		}
	}
	for c := range localLifecycle {
		if !slices.Contains(commands, c) {
			t.Errorf("localLifecycle names %q, which is not a confirm-class command", c)
		}
	}
	for c := range hookStaging {
		if !slices.Contains(commands, c) {
			t.Errorf("hookStaging names %q, which is not a confirm-class command", c)
		}
	}
}

// Codex must ask before, or refuse, every confirm-class command that is not
// local process lifecycle.
func TestConfirmCommandsPromptInCodex(t *testing.T) {
	codex, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex unavailable")
	}
	rules := repoPath(".codex", "rules", "canary.rules")
	for _, c := range confirmCommands() {
		if localLifecycle[c] {
			continue
		}
		args := append([]string{"execpolicy", "check", "--rules", rules, "--", "canary"}, strings.Fields(c)...)
		out, err := exec.Command(codex, append(args, "X1")...).Output()
		if err != nil {
			t.Fatalf("codex execpolicy on %q: %v", c, err)
		}
		var got struct {
			Decision string `json:"decision"`
		}
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("codex execpolicy on %q: %v: %s", c, err, out)
		}
		if got.Decision != "prompt" && got.Decision != "forbidden" {
			t.Errorf("Codex decides %q for confirm-class command %q; want prompt or forbidden", got.Decision, c)
		}
	}
	for _, line := range ownerPolicyWrites {
		args := append([]string{"execpolicy", "check", "--rules", rules, "--"}, strings.Fields(line)...)
		out, err := exec.Command(codex, args...).Output()
		if err != nil {
			t.Fatalf("codex execpolicy on %q: %v", line, err)
		}
		var got struct {
			Decision string `json:"decision"`
		}
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("codex execpolicy on %q: %v: %s", line, err, out)
		}
		if got.Decision != "forbidden" {
			t.Errorf("Codex decides %q for Rulebook policy edit %q; want forbidden", got.Decision, line)
		}
	}
}

// allowedTools reads the Bash patterns the plugin's skill and the example
// settings approve ahead of time.
func allowedTools(t *testing.T) map[string][]string {
	t.Helper()
	skill, err := os.ReadFile(repoPath("claude-plugin", "skills", "canary", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for line := range strings.SplitSeq(string(skill), "\n") {
		if pattern, ok := strings.CutPrefix(line, "  - Bash("); ok {
			out["SKILL.md"] = append(out["SKILL.md"], strings.TrimSuffix(pattern, ")"))
		}
	}
	raw, err := os.ReadFile(repoPath("examples", "canary.settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatal(err)
	}
	for _, entry := range settings.Permissions.Allow {
		if pattern, ok := strings.CutPrefix(entry, "Bash("); ok {
			out["canary.settings.json"] = append(out["canary.settings.json"], strings.TrimSuffix(pattern, ")"))
		}
	}
	return out
}

// A pattern ending in * approves every command that starts with it, so a
// read's pattern must not run on into a write below the same words.
func TestNoPreApprovalCoversAConfirmCommand(t *testing.T) {
	lines := slices.Clone(ownerPolicyWrites)
	for _, c := range confirmCommands() {
		lines = append(lines, "canary "+c)
	}
	approved := allowedTools(t)
	if len(approved) != 2 {
		t.Fatalf("read the approvals of %d files, want 2", len(approved))
	}
	for source, patterns := range approved {
		for _, pattern := range patterns {
			prefix, open := strings.CutSuffix(pattern, "*")
			for _, line := range lines {
				if line == pattern || open && strings.HasPrefix(line, prefix) {
					t.Errorf("%s approves %q ahead of time through Bash(%s)", source, line, pattern)
				}
			}
		}
	}
}
