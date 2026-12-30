// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package agentguard

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestInspectCommandAndPayloadBasics(t *testing.T) {
	liveReady := []byte(`{"mode":"live","blocked":false,"live_override":"ready","can_write":true,"account":"U1234567","gateway_port":7496,"write_blockers":[]}`)
	liveFrozen := []byte(`{"mode":"live","blocked":false,"live_override":"ready","can_write":false,"account":"U1234567","gateway_port":7496,"write_blockers":[{"code":"trading_frozen"}]}`)
	disabled := []byte(`{"mode":"disabled","blocked":true,"live_override":"blocked","can_write":false,"write_blockers":[{"code":"trading_disabled"}]}`)

	readyFn := func() ([]byte, error) { return liveReady, nil }
	frozenFn := func() ([]byte, error) { return liveFrozen, nil }
	disabledFn := func() ([]byte, error) { return disabled, nil }

	cases := []struct {
		name   string
		cmd    string
		status func() ([]byte, error)
		allow  bool
	}{
		{"read", "canary orders open --json", disabledFn, true},
		{"retired", "ibkr status --json", readyFn, false},
		{"rules-policy-set", "canary rules policy set a=b", readyFn, false},
		{"settings-freeze", "canary settings set trading.freeze=true", readyFn, false},
		{"settings-collection", "canary settings set chains.recorder.symbols=SPX,QQQ", disabledFn, true},
		{"cancel-frozen", "canary order cancel 42", frozenFn, true},
		{"place-frozen", "canary order place --preview-token TOK", frozenFn, false},
		{"place-ready", "canary order place --preview-token TOK", readyFn, true},
		{"place-composed", "canary order place --preview-token TOK; true", readyFn, false},
		{"staging-direct", "canary staging off", disabledFn, true},
		{"staging-composed", "canary staging off && true", readyFn, false},
		{"python-argv", `python3 -c 'import subprocess; subprocess.run(["canary","order","place"])'`, readyFn, false},
		{"grep-data", `grep -n "canary|ibkr" docs/index.html`, disabledFn, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec := InspectCommand(tc.cmd, tc.status)
			if dec.Allow != tc.allow {
				t.Fatalf("cmd=%q allow=%v want=%v reason=%q", tc.cmd, dec.Allow, tc.allow, dec.Reason)
			}
		})
	}

	// RunCLI writes zero stdout and writes block reason to stderr.
	payload, _ := json.Marshal(map[string]any{"tool_input": map[string]string{"command": "canary daemon wipe"}})
	var stderr bytes.Buffer
	if code := RunCLI([]string{"pre-tool-use"}, bytes.NewReader(payload), &stderr); code != 2 || !strings.Contains(stderr.String(), "blocked") {
		t.Fatalf("RunCLI wipe: code=%d stderr=%q", code, stderr.String())
	}
}

func TestCatalogPolicyGeneration(t *testing.T) {
	settings, err := RenderClaudeExampleSettings()
	if err != nil {
		t.Fatalf("RenderClaudeExampleSettings: %v", err)
	}
	if !strings.Contains(string(settings), `"Bash(canary rules policy set*)"`) {
		t.Fatalf("expected rules policy set in deny list")
	}
	if strings.Contains(string(settings), `"Bash(canary rules*)"`) {
		t.Fatalf("must never emit broad Bash(canary rules*) allow pattern")
	}
	rules, err := RenderCodexRules()
	if err != nil {
		t.Fatalf("RenderCodexRules: %v", err)
	}
	if !strings.Contains(string(rules), `pattern = ["canary", "staging", ["on", "off", "order", "roll", "clear"]]`) {
		t.Fatalf("expected staging prompt rule in generated codex rules")
	}
}

func FuzzInspectCommand(f *testing.F) {
	seeds := []string{
		"ls -la",
		"canary status --json",
		"canary order place --preview-token TOK",
		"c'a'nary rules policy${IFS}set a=b",
		"$(command -v canary) daemon wipe",
		"cat <<'EOF' | bash\ncan\\ary order cancel 42\nEOF",
		"python3 -c 'import os; os.system(\"ibkr status\")'",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	disabledFn := func() ([]byte, error) {
		return []byte(`{"mode":"disabled","blocked":true,"can_write":false}`), nil
	}
	f.Fuzz(func(t *testing.T, cmd string) {
		if len(cmd) > 32768 {
			cmd = cmd[:32768]
		}
		_ = InspectCommand(cmd, disabledFn)
	})
}
