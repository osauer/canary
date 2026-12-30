// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func buildTestCanaryBinaries(t *testing.T) (canaryBin, simBin string) {
	t.Helper()
	repoRoot := findCanaryRepoRoot()
	if repoRoot == "" {
		t.Fatal("could not locate canary repository root")
	}
	binDir := t.TempDir()
	canaryBin = filepath.Join(binDir, "canary")
	simBin = filepath.Join(binDir, "canary-sim")

	for pkg, dst := range map[string]string{
		"./cmd/canary":     canaryBin,
		"./cmd/canary-sim": simBin,
	} {
		cmd := exec.Command("go", "build", "-o", dst, pkg)
		cmd.Dir = repoRoot
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", pkg, err, out)
		}
	}
	return canaryBin, simBin
}

func isolatedTestEnv(t *testing.T, canaryBin string) []string {
	t.Helper()
	fakeOp := t.TempDir()
	return []string{
		"PATH=" + filepath.Dir(canaryBin) + ":/usr/bin:/bin",
		"CANARY_BIN=" + canaryBin,
		"HOME=" + fakeOp,
		"XDG_CONFIG_HOME=" + filepath.Join(fakeOp, "config"),
		"XDG_STATE_HOME=" + filepath.Join(fakeOp, "state"),
		"XDG_CACHE_HOME=" + filepath.Join(fakeOp, "cache"),
		"XDG_DATA_HOME=" + filepath.Join(fakeOp, "data"),
		"XDG_RUNTIME_DIR=" + filepath.Join(fakeOp, "run"),
	}
}

// stackRecorder stands in for the canary binary a canary-sim child runs: a
// script that notes the stack directory of each run (its CANARY_SOCKET's
// directory) and runs the real binary. A leak check reads its own stacks
// from it, never a glob of /tmp, where another session's demo may be
// running (the check once failed on one).
type stackRecorder struct {
	bin, notes string
}

func newStackRecorder(t *testing.T, canaryBin string) *stackRecorder {
	t.Helper()
	dir := t.TempDir()
	r := &stackRecorder{bin: filepath.Join(dir, "canary"), notes: filepath.Join(dir, "stacks")}
	script := "#!/bin/sh\ndirname \"$CANARY_SOCKET\" >>" + shellQuote(r.notes) + "\nexec " + shellQuote(canaryBin) + " \"$@\"\n"
	if err := os.WriteFile(r.bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return r
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// stacks are the stack directories recorded so far, in order, once each.
func (r *stackRecorder) stacks(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(r.notes)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	var out []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		if line != "" && !slices.Contains(out, line) {
			out = append(out, line)
		}
	}
	return out
}

// requireRemoved fails unless the runs since from (a count of stacks()) ran
// in at least one stack and every one of those directories is gone.
func (r *stackRecorder) requireRemoved(t *testing.T, from int, after string) {
	t.Helper()
	stacks := r.stacks(t)
	if len(stacks) <= from {
		t.Fatalf("no canary run recorded its stack during %s", after)
	}
	for _, dir := range stacks[from:] {
		if !strings.HasPrefix(filepath.Base(dir), "canary-demo-") {
			t.Fatalf("a run during %s used the stack %s, not a demo directory", after, dir)
		}
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("ephemeral demo dir leaked after %s: %s (%v)", after, dir, err)
		}
	}
}

func TestCanarySimTurnkeyDemoExecAndMCP(t *testing.T) {
	t.Parallel()
	canaryBin, simBin := buildTestCanaryBinaries(t)
	rec := newStackRecorder(t, canaryBin)
	env := isolatedTestEnv(t, rec.bin)

	t.Run("exec_surfaces_and_cleanup", func(t *testing.T) {
		from := len(rec.stacks(t))

		for _, tc := range []struct {
			name   string
			args   []string
			verify func(t *testing.T, raw []byte)
		}{
			{
				name: "rules",
				args: []string{"exec", "rules", "--json"},
				verify: func(t *testing.T, raw []byte) {
					var res struct {
						BreachCounts map[string]int `json:"breach_counts"`
						Rules        []struct {
							ID     string `json:"id"`
							Status string `json:"status"`
						} `json:"rules"`
					}
					if err := json.Unmarshal(raw, &res); err != nil {
						t.Fatalf("rules json: %v\n%s", err, raw)
					}
					if res.BreachCounts["act"] == 0 {
						t.Fatalf("expected at least one Rulebook breach/act, got %+v", res.BreachCounts)
					}
					statuses := map[string]string{}
					for _, r := range res.Rules {
						statuses[r.ID] = r.Status
					}
					if statuses["single_name_exposure"] != "act" {
						t.Fatalf("expected SYNA single_name_exposure=act, got %q", statuses["single_name_exposure"])
					}
					if statuses["expiry_runway"] != "act" {
						t.Fatalf("expected expiry_runway=act, got %q", statuses["expiry_runway"])
					}
				},
			},
			{
				name: "edge",
				args: []string{"exec", "edge", "--json"},
				verify: func(t *testing.T, raw []byte) {
					var res struct {
						State   string `json:"state"`
						Account *struct {
							ProfitLossBase float64 `json:"profit_loss_base"`
						} `json:"account"`
						Patterns []json.RawMessage `json:"patterns"`
					}
					if err := json.Unmarshal(raw, &res); err != nil {
						t.Fatalf("edge json: %v\n%s", err, raw)
					}
					if res.State != "current" || len(res.Patterns) == 0 {
						t.Fatalf("unexpected edge result: state=%q patterns=%d", res.State, len(res.Patterns))
					}
					if res.Account == nil || res.Account.ProfitLossBase <= 0 {
						t.Fatalf("expected positive demo profit/loss after deposit, got %+v", res.Account)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cmd := exec.Command(simBin, tc.args...)
				cmd.Env = env
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				if err := cmd.Run(); err != nil {
					t.Fatalf("%v failed: %v\nstderr:\n%s\nstdout:\n%s", tc.args, err, stderr.String(), stdout.String())
				}
				tc.verify(t, stdout.Bytes())
			})
		}

		rec.requireRemoved(t, from, "exec")
	})

	t.Run("demo_json_tour", func(t *testing.T) {
		from := len(rec.stacks(t))

		cmd := exec.Command(simBin, "demo", "--json")
		cmd.Env = env
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("demo --json failed: %v\nstderr:\n%s\nstdout:\n%s", err, stderr.String(), stdout.String())
		}
		var doc struct {
			Demo    bool                       `json:"demo"`
			Account string                     `json:"account"`
			Banner  string                     `json:"banner"`
			Tour    map[string]json.RawMessage `json:"tour"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
			t.Fatalf("invalid demo json: %v\n%s", err, stdout.String())
		}
		if !doc.Demo || doc.Account != "U1234567" || !strings.Contains(doc.Banner, "U1234567") {
			t.Fatalf("unexpected demo metadata: %+v", doc)
		}
		for _, key := range []string{"brief", "positions", "rules", "proposals", "regime", "edge", "recon"} {
			if !json.Valid(doc.Tour[key]) {
				t.Fatalf("missing or invalid tour[%q]", key)
			}
		}
		if !bytes.Contains(doc.Tour["proposals"], []byte("risk_reduction")) {
			t.Fatalf("expected risk_reduction proposal in tour, got: %s", doc.Tour["proposals"])
		}
		if !bytes.Contains(doc.Tour["positions"], []byte("SYNH")) {
			t.Fatalf("expected SYNH in positions tour, got: %s", doc.Tour["positions"])
		}

		rec.requireRemoved(t, from, "demo")
	})

	t.Run("mcp_stdio_clean_and_staging", func(t *testing.T) {
		from := len(rec.stacks(t))

		cmd := exec.Command(simBin, "mcp")
		cmd.Env = env
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdoutPipe, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
				_, _ = cmd.Process.Wait()
			}
		})

		reader := bufio.NewScanner(stdoutPipe)
		reader.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		readResp := func(wantID int) map[string]any {
			t.Helper()
			done := make(chan bool, 1)
			var line []byte
			go func() {
				ok := reader.Scan()
				if ok {
					line = append([]byte(nil), reader.Bytes()...)
				}
				done <- ok
			}()
			select {
			case ok := <-done:
				if !ok {
					t.Fatalf("EOF reading MCP response id=%d (scanErr=%v stderr=%s)", wantID, reader.Err(), stderr.String())
				}
			case <-time.After(30 * time.Second):
				t.Fatalf("timeout waiting for MCP response id=%d (stderr=%s)", wantID, stderr.String())
			}
			var msg map[string]any
			if err := json.Unmarshal(line, &msg); err != nil {
				t.Fatalf("non-JSON line emitted on MCP stdout: %q (%v)", string(line), err)
			}
			if id, _ := msg["id"].(float64); int(id) != wantID {
				t.Fatalf("unexpected JSON-RPC id=%v want=%d: %s", msg["id"], wantID, line)
			}
			if msg["error"] != nil {
				t.Fatalf("JSON-RPC error on id=%d: %s", wantID, line)
			}
			return msg
		}

		writeMsg := func(v any) {
			t.Helper()
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := stdin.Write(append(b, '\n')); err != nil {
				t.Fatal(err)
			}
		}

		writeMsg(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "initialize",
			"params": map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{},
				"clientInfo":      map[string]any{"name": "canary-sim-test", "version": "1.0"},
			},
		})
		_ = readResp(1)

		writeMsg(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})

		writeMsg(map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/list",
		})
		listResp := readResp(2)
		listRaw, _ := json.Marshal(listResp["result"])
		for _, wantTool := range []string{"canary_brief", "canary_chains_live", "canary_chains_expiries", "canary_staging_order"} {
			if !bytes.Contains(listRaw, []byte(wantTool)) {
				t.Fatalf("tools/list missing %s: %s", wantTool, listRaw)
			}
		}
		for _, forbidden := range []string{"canary_order_place", "canary_order_cancel", "canary_order_modify"} {
			if bytes.Contains(listRaw, []byte(forbidden)) {
				t.Fatalf("tools/list exposed forbidden order mutation tool %s", forbidden)
			}
		}

		writeMsg(map[string]any{
			"jsonrpc": "2.0",
			"id":      3,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "canary_brief",
				"arguments": map[string]any{},
			},
		})
		briefResp := readResp(3)
		briefRaw, _ := json.Marshal(briefResp["result"])
		if !bytes.Contains(briefRaw, []byte("U1234567")) && !bytes.Contains(briefRaw, []byte("Daily brief")) && !bytes.Contains(briefRaw, []byte("policy")) {
			t.Fatalf("unexpected canary_brief payload: %s", briefRaw)
		}

		writeMsg(map[string]any{
			"jsonrpc": "2.0",
			"id":      4,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "canary_staging_order",
				"arguments": map[string]any{
					"action":      "SELL",
					"symbol":      "SYNA",
					"quantity":    10,
					"limit_price": 50.00,
				},
			},
		})
		stageResp := readResp(4)
		stageRaw, _ := json.Marshal(stageResp["result"])
		if !bytes.Contains(stageRaw, []byte(`"staged":true`)) && !bytes.Contains(stageRaw, []byte(`\"staged\":true`)) {
			t.Fatalf("expected staged=true from canary_staging_order, got: %s", stageRaw)
		}

		_ = stdin.Close()
		waitDone := make(chan error, 1)
		go func() { waitDone <- cmd.Wait() }()
		select {
		case err := <-waitDone:
			if err != nil {
				t.Fatalf("canary-sim mcp exited non-zero: %v\nstderr:\n%s", err, stderr.String())
			}
		case <-time.After(20 * time.Second):
			t.Fatal("canary-sim mcp did not exit cleanly on stdin close")
		}

		rec.requireRemoved(t, from, "mcp")
	})
}

// Run from a checkout, the simulator runs that checkout's canary and never one
// installed on the machine: an older release that answers for a change
// makes it look unmade.
func TestTheSimulatorRunsItsOwnCheckout(t *testing.T) {
	installed := t.TempDir()
	if err := os.WriteFile(filepath.Join(installed, "canary"), []byte("#!/bin/sh\nexit 99\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CANARY_BIN", "")
	t.Setenv("PATH", installed+string(os.PathListSeparator)+os.Getenv("PATH"))
	stackDir := t.TempDir()
	runner, err := resolveCanaryRunner(stackDir)
	if err != nil {
		t.Fatal(err)
	}
	if runner.bin != filepath.Join(stackDir, "canary") || !isExecutableFile(runner.bin) {
		t.Fatalf("runs %s, want the canary built from this checkout", runner.bin)
	}
}
