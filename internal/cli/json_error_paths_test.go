// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// stderrObjects decodes standard error as one JSON object per line and fails
// on anything else.
func stderrObjects(t *testing.T, stderr string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.Lines(stderr) {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("standard error holds more than JSON lines: %q", stderr)
		}
		out = append(out, m)
	}
	return out
}

// With --json, every failure leaves standard output empty and one JSON object
// on standard error, whichever part of the command found it.
func TestEveryFailureIsOneJSONObject(t *testing.T) {
	run := func(cmd string, args ...string) func(io.Writer, io.Writer) int {
		return func(stdout, stderr io.Writer) int {
			return Run(t.Context(), &Env{Stdout: stdout, Stderr: stderr, Conn: failingDaemonConn{err: &rpc.Error{Code: "trading_disabled", Message: "no"}}}, cmd, args)
		}
	}
	restart := func(args ...string) func(io.Writer, io.Writer) int {
		return func(stdout, stderr io.Writer) int { return RunRestart(t.Context(), args, stdout, stderr) }
	}
	localPolicy := func(args ...string) func(io.Writer, io.Writer) int {
		return func(stdout, stderr io.Writer) int {
			return RunPolicyLocal(t.Context(), &Env{Stdout: stdout, Stderr: stderr}, args)
		}
	}
	for name, tc := range map[string]struct {
		run   func(stdout, stderr io.Writer) int
		exit  int
		code  string
		error string
	}{
		"unknown command":     {run("nonsense", "--json"), 2, "usage", `unknown subcommand "nonsense"`},
		"unknown action":      {run("orders", "nonsense", "--json"), 1, "", "usage is"},
		"unexpected argument": {run("brief", "details", "--json"), 2, "usage", "did you mean --details?"},
		"undefined flag":      {run("account", "--json", "--nonsense"), 2, "usage", "-nonsense"},
		"bad flag value":      {run("orders", "history", "--limit", "x", "--json"), 2, "usage", "limit"},
		"missing argument":    {run("strategy", "--json"), 2, "usage", "strategy ID is required"},
		"daemon error":        {run("account", "--json"), 1, "trading_disabled", "no"},
		"flag spelt out":      {run("account", "--json=1", "--nonsense"), 2, "usage", "-nonsense"},
		"restart flag":        {restart("--json", "--nonsense"), 2, "usage", "-nonsense"},
		"restart argument":    {restart("app", "--json"), 2, "usage", "did you mean --app?"},
		"restart combination": {restart("--json", "--addr", "x"), 2, "usage", "require --app"},
		"stop timeout": {func(stdout, stderr io.Writer) int {
			return RunStop(t.Context(), []string{"--json", "--timeout", "0s"}, strings.NewReader(""), stdout, stderr)
		}, 2, "usage", "--timeout must be positive"},
		"update has no such flag": {func(stdout, stderr io.Writer) int {
			return RunUpdate(t.Context(), []string{"--json"}, "v1.0.0", strings.NewReader(""), stdout, stderr)
		}, 2, "usage", "-json"},
		"local policy flag":  {localPolicy("ensure", "--json", "--nonsense"), 2, "usage", "-nonsense"},
		"local policy words": {localPolicy("check", "extra", "--offline", "--json"), 1, "", "usage is"},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if exit := tc.run(&stdout, &stderr); exit != tc.exit {
				t.Errorf("exit = %d, want %d", exit, tc.exit)
			}
			if stdout.Len() != 0 {
				t.Errorf("standard output = %q, want nothing", stdout.String())
			}
			got := stderrObjects(t, stderr.String())
			if len(got) != 1 {
				t.Fatalf("standard error = %q, want one object", stderr.String())
			}
			message, _ := got[0]["error"].(string)
			code, _ := got[0]["code"].(string)
			if code != tc.code || !strings.Contains(message, tc.error) {
				t.Errorf("object = %v, want code %q and an error holding %q", got[0], tc.code, tc.error)
			}
		})
	}
}

// The code is the daemon's typed one, however the message is worded; words
// that merely look like a code are not one.
func TestJSONErrorCodeIsTyped(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code any
	}{
		{&rpc.Error{Code: rpc.CodeTimeout, Message: "after gateway_unavailable"}, rpc.CodeTimeout},
		{fmt.Errorf("read: %w", &rpc.Error{Code: rpc.CodeSymbolInactive, Message: "x"}), rpc.CodeSymbolInactive},
		{errors.New("gateway_unavailable: text"), nil},
	} {
		var stdout, stderr bytes.Buffer
		Run(t.Context(), &Env{Stdout: &stdout, Stderr: &stderr, Conn: failingDaemonConn{err: tc.err}}, "account", []string{"--json"})
		if got := stderrObjects(t, stderr.String()); len(got) != 1 || got[0]["code"] != tc.code {
			t.Errorf("%v: %v, want code %v", tc.err, got, tc.code)
		}
	}
}

// Without --json a flag error reads as before: the problem on standard error
// and the usage. Help that was asked for is not an error, with --json too.
func TestFlagErrorStaysReadableWithoutJSON(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if exit := Run(t.Context(), &Env{Stdout: &stdout, Stderr: &stderr}, "account", []string{"--nonsense"}); exit != 2 {
		t.Fatalf("exit = %d", exit)
	}
	if !strings.Contains(stderr.String(), "flag provided but not defined: -nonsense") || !strings.Contains(stdout.String(), "Usage: canary account") {
		t.Errorf("stdout = %q, stderr = %q", stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	exit := Run(t.Context(), &Env{HelpOnly: true, Stdout: &stdout, Stderr: &stderr}, "account", []string{"--json", "--help"})
	if exit != 0 || stderr.Len() != 0 || !strings.Contains(stdout.String(), "Usage: canary account") {
		t.Errorf("help: exit %d, stdout %q, stderr %q", exit, stdout.String(), stderr.String())
	}
}
