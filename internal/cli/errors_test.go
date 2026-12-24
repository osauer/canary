// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// restart and stop write what went wrong as prose, several lines of it. With
// --json the lines become one error, and on success one warning each.
func TestLocalProcessProseBecomesJSONLines(t *testing.T) {
	prose := func(exit int) func(io.Writer) int {
		return func(stderr io.Writer) int {
			fmt.Fprintln(stderr, "canary restart: first")
			fmt.Fprintln(stderr, "canary restart: second")
			return exit
		}
	}
	var stderr bytes.Buffer
	env := (&Env{Stderr: &stderr}).forArgs("restart", []string{"--json"})
	if exit := env.runProse(prose(1)); exit != 1 {
		t.Fatalf("exit = %d", exit)
	}
	if got := stderrObjects(t, stderr.String()); len(got) != 1 || got[0]["error"] != "restart: first\nrestart: second" {
		t.Errorf("failure = %q", stderr.String())
	}
	stderr.Reset()
	env.runProse(prose(0))
	if got := stderrObjects(t, stderr.String()); len(got) != 2 || got[0]["warning"] != "restart: first" || got[1]["error"] != nil {
		t.Errorf("success = %q", stderr.String())
	}
	stderr.Reset()
	(&Env{Stderr: &stderr}).runProse(prose(1))
	if stderr.String() != "canary restart: first\ncanary restart: second\n" {
		t.Errorf("without --json = %q", stderr.String())
	}
}

// What cmd/canary finds before a command runs takes the same two forms.
func TestReportsBeforeTheCommandRuns(t *testing.T) {
	var stderr bytes.Buffer
	if exit := ReportFailure(&stderr, "account", []string{"--json"}, CodeDaemonUnavailable, errors.New("socket missing")); exit != 1 {
		t.Errorf("exit = %d", exit)
	}
	if got := stderrObjects(t, stderr.String()); len(got) != 1 || got[0]["code"] != CodeDaemonUnavailable || got[0]["error"] != "socket missing" {
		t.Errorf("--json: %q", stderr.String())
	}
	stderr.Reset()
	if exit := ReportFailure(&stderr, "account", nil, CodeUsage, errors.New("bad")); exit != 2 || stderr.String() != "canary: bad\n" {
		t.Errorf("plain: exit %d, %q", exit, stderr.String())
	}
	stderr.Reset()
	ReportWarning(&stderr, "account", []string{"--json"}, "versions differ")
	if got := stderrObjects(t, stderr.String()); len(got) != 1 || got[0]["warning"] != "versions differ" {
		t.Errorf("--json warning: %q", stderr.String())
	}
	stderr.Reset()
	ReportWarning(&stderr, "account", nil, "versions differ")
	if stderr.String() != "canary: warning: versions differ\n" {
		t.Errorf("plain warning: %q", stderr.String())
	}
}

// A refusal's reason and gates reach a script beside its code.
func TestJSONErrorsCarryTheRefusal(t *testing.T) {
	var stderr bytes.Buffer
	env := (&Env{Stderr: &stderr}).forArgs("account", []string{"--json"})
	refused := &rpc.Error{Code: rpc.CodeTradingDisabled, Message: "trading disabled: wrong account", Reason: "account_mismatch",
		Blockers: []rpc.TradingBlocker{{Code: "account_mismatch", Message: "wrong account", Action: "log in to the pinned account"}}}
	if exit := fail(env, "account: %v", fmt.Errorf("call: %w", refused)); exit != 1 {
		t.Fatalf("exit = %d", exit)
	}
	got := stderrObjects(t, stderr.String())
	if len(got) != 1 || got[0]["code"] != rpc.CodeTradingDisabled || got[0]["reason"] != "account_mismatch" {
		t.Fatalf("error = %q", stderr.String())
	}
	blockers, _ := got[0]["blockers"].([]any)
	if len(blockers) != 1 || blockers[0].(map[string]any)["action"] != "log in to the pinned account" {
		t.Fatalf("blockers = %q", stderr.String())
	}
}
