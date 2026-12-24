// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/rpc"
)

// asCanary makes the test binary run main, so a test sees what the process
// writes and how it exits.
const asCanary = "CANARY_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(asCanary) != "" {
		version = "v9.9.9"
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runCanary runs the program against socket alone, with no other state.
func runCanary(t *testing.T, socket string, env []string, args ...string) (stdout, stderr string, exit int) {
	t.Helper()
	home := t.TempDir()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append([]string{asCanary + "=1", "HOME=" + home, "XDG_CONFIG_HOME=" + home, "XDG_STATE_HOME=" + home, "XDG_CACHE_HOME=" + home, "CANARY_SOCKET=" + socket}, env...)
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		status, ok := errors.AsType[*exec.ExitError](err)
		if !ok {
			t.Fatal(err)
		}
		exit = status.ExitCode()
	}
	return out.String(), errs.String(), exit
}

func socketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "canary-main")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "s")
}

// What goes wrong before a command runs is one JSON object too, and a
// difference between the CLI's and the daemon's version never puts prose in
// front of it.
func TestJSONFailuresAroundTheCommand(t *testing.T) {
	stopped := socketPath(t)
	// A recorded stop keeps every request from starting a daemon.
	if err := dial.InhibitAutostart(stopped); err != nil {
		t.Fatal(err)
	}
	refusing := socketPath(t)
	ln, err := net.Listen("unix", refusing)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				dec, enc := json.NewDecoder(c), json.NewEncoder(c)
				var req rpc.Request
				for dec.Decode(&req) == nil {
					resp := rpc.Response{ID: req.ID, Error: &rpc.Error{Code: rpc.CodeTimeout, Message: "too slow"}}
					if req.Method == rpc.MethodStatusHealth {
						resp = rpc.Response{ID: req.ID, Ok: true, Result: json.RawMessage(`{"daemon_version":"v9.9.8"}`)}
					}
					_ = enc.Encode(resp)
				}
			}()
		}
	}()

	for name, tc := range map[string]struct {
		socket   string
		env      []string
		args     []string
		exit     int
		code     string
		warnings int
	}{
		"unknown command":  {stopped, nil, []string{"nonsense", "--json"}, 2, "usage", 0},
		"retired variable": {stopped, []string{"IBKR_LOG=x"}, []string{"account", "--json"}, 2, "usage", 0},
		"no daemon":        {stopped, nil, []string{"account", "--json"}, 1, "daemon_unavailable", 0},
		"version skew":     {refusing, nil, []string{"account", "--json"}, 1, rpc.CodeTimeout, 1},
	} {
		t.Run(name, func(t *testing.T) {
			stdout, stderr, exit := runCanary(t, tc.socket, tc.env, tc.args...)
			if exit != tc.exit || stdout != "" {
				t.Errorf("exit = %d, want %d; standard output = %q", exit, tc.exit, stdout)
			}
			var failures, warnings int
			for line := range strings.Lines(stderr) {
				var got struct {
					Error   string `json:"error"`
					Code    string `json:"code"`
					Warning string `json:"warning"`
				}
				if err := json.Unmarshal([]byte(line), &got); err != nil {
					t.Fatalf("standard error holds more than JSON lines: %q", stderr)
				}
				if got.Warning != "" {
					warnings++
					continue
				}
				failures++
				if got.Error == "" || got.Code != tc.code {
					t.Errorf("failure = %+v, want code %q", got, tc.code)
				}
			}
			if failures != 1 || warnings != tc.warnings {
				t.Errorf("standard error = %q, want one failure and %d warnings", stderr, tc.warnings)
			}
		})
	}

	// Without --json both are lines a person reads.
	_, stderr, exit := runCanary(t, refusing, nil, "account")
	if exit != 1 || !strings.Contains(stderr, "canary: warning: CLI version v9.9.9 does not match daemon version v9.9.8") || !strings.Contains(stderr, "canary: account: timeout: too slow") {
		t.Errorf("plain: exit %d, standard error %q", exit, stderr)
	}
}
