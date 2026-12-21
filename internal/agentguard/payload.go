// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package agentguard implements Canary's PreToolUse CLI safety hook. It
// parses agent tool payloads, scans shell commands with taint tracking, and
// refuses retired executable names, owner-only policy/settings edits,
// destructive daemon actions, composed/indirect writes, and broker writes
// when trading.status is not write-ready.
package agentguard

import (
	"bytes"
	"encoding/json"
	"path"
	"regexp"
	"strings"
)

const maxCommandBytes = 16384

var (
	cliNameWordRE = regexp.MustCompile(`(^|[^A-Za-z0-9_-])(ibkr|canary)([^A-Za-z0-9_-]|$)`)
	mentionRE     = buildMentionRE()
	reachRE       = buildReachRE()
)

func buildMentionRE() *regexp.Regexp {
	q := `[\\'"\n]*`
	return regexp.MustCompile("c" + q + "a" + q + "n" + q + "a" + q + "r" + q + "y|i" + q + "b" + q + "k" + q + "r")
}

func buildReachRE() *regexp.Regexp {
	g := `[\[\]\\'"*{},\n]*`
	var parts []string
	for _, name := range []string{"canary", "ibkr"} {
		var sb strings.Builder
		for i := range len(name) {
			if i > 0 {
				sb.WriteString(g)
			}
			sb.WriteString("(")
			sb.WriteByte(name[i])
			sb.WriteString(`|\?|\[[^\]]*\])`)
		}
		parts = append(parts, sb.String())
	}
	return regexp.MustCompile(strings.Join(parts, "|"))
}

// payloadMentionsCLI reports whether raw text mentions canary or ibkr as a word.
func payloadMentionsCLI(raw string) bool {
	return cliNameWordRE.MatchString(raw)
}

// canReachCLI reports whether commandLine could spell or expand to canary or ibkr.
func canReachCLI(commandLine string) bool {
	return reachRE.MatchString(commandLine) || strings.Contains(commandLine, "$'")
}

// extractPayloadCommand pulls the command string from Claude Code / Codex
// PreToolUse JSON payloads. Returns (cmd, toolInputFallback, ok).
// If ok is false and toolInputFallback mentions the CLI, the caller must fail closed.
func extractPayloadCommand(raw []byte) (cmd string, fallback string, ok bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", "", true
	}
	var root map[string]any
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return "", string(raw), false
	}

	candidates := []any{
		lookupPath(root, "tool_input", "command"),
		lookupPath(root, "tool_input", "cmd"),
		lookupPath(root, "tool", "input", "command"),
		lookupPath(root, "input", "command"),
		lookupPath(root, "arguments", "command"),
		lookupPath(root, "params", "command"),
		lookupPath(root, "command"),
		lookupPath(root, "cmd"),
		lookupPath(root, "tool_input", "args"),
		lookupPath(root, "args"),
		lookupPath(root, "argv"),
	}
	for _, c := range candidates {
		if s := valueAsCommand(c); strings.TrimSpace(s) != "" {
			return s, "", true
		}
	}

	// Only inspect the tool input subtree when no command field was found;
	// fields like "cwd": "/home/dev/canary" must not trigger a false block.
	for _, sub := range []any{
		lookupPath(root, "tool_input"),
		lookupPath(root, "tool", "input"),
		lookupPath(root, "input"),
		lookupPath(root, "arguments"),
		lookupPath(root, "params"),
	} {
		if sub != nil {
			b, err := json.Marshal(sub)
			if err == nil {
				return "", string(b), false
			}
		}
	}
	return "", "", true
}

func lookupPath(obj map[string]any, keys ...string) any {
	var cur any = obj
	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		v, exists := m[k]
		if !exists {
			return nil
		}
		cur = v
	}
	return cur
}

func valueAsCommand(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		if len(x) == 0 {
			return ""
		}
		argv := make([]string, len(x))
		for i, elem := range x {
			switch s := elem.(type) {
			case string:
				argv[i] = s
			default:
				b, _ := json.Marshal(s)
				argv[i] = string(b)
			}
		}
		if len(argv) >= 3 {
			base := path.Base(argv[0])
			switch base {
			case "sh", "bash", "zsh", "dash", "ksh":
				if strings.HasPrefix(argv[1], "-") && strings.Contains(argv[1], "c") {
					return argv[2]
				}
			}
		}
		quoted := make([]string, len(argv))
		for i, a := range argv {
			quoted[i] = shellSingleQuote(a)
		}
		return strings.Join(quoted, " ")
	default:
		return ""
	}
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
